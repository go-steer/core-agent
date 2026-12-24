---
title: Configuration
---


## The `.agents/` directory

`core-agent` walks up from the working directory looking for a folder named `.agents/`, analogous to how `git` looks for `.git`. The first match wins. Everything `core-agent` reads or writes for a project lives there:

```
.agents/
├── config.json          # this file — provider, model, permissions, scope, telemetry, etc.
├── mcp.json             # MCP server declarations (see MCP page)
├── skills/              # SKILL.md bundles (see Skills page)
└── sessions/            # one-shot transcripts; auto-written, safe to .gitignore
```

You don't have to create `.agents/` — without it, `core-agent` runs with built-in defaults and skips the project-specific bits (no transcripts, no MCP, no skills). It's required only when you want to customize.

### User-scope directories

Beyond the project `.agents/`, `core-agent` reads a few user-scope paths for assets that follow you across projects:

| Path | Contents | Notes |
|---|---|---|
| `~/.agents/` | `AGENTS.md`, `AGENTS.d/*.md`, `skills/`, `mcp.json` | Portable user assets, layered under project scope but above the legacy `~/.core-agent/` fallback. Use this as the primary user root. |
| `~/.core-agent/` | `AGENTS.md`, `AGENTS.d/*.md`, `skills/`, `pricing.json` | Historical user root plus runtime cache (`pricing.json` — auto-fetched pricing data, `/pricing set` writes). `AGENTS.md` + `skills/` remain read here as a lower-precedence fallback. |

Per-loader precedence (higher-scope entries win on collision):

- **Skills**: `<project>/.agents/skills/` > `~/.agents/skills/` > `~/.core-agent/skills/` — merged via overlay; project wins on skill-name collision.
- **AGENTS.md**: user (`~/.core-agent/`) → user-home (`~/.agents/`) → project — concatenated in order; canonical-path visited-set dedupes cross-scope duplicates.
- **MCP servers**: `<project>/.agents/mcp.json` > `~/.agents/mcp.json` — merged by server-name key; project wins on collision. Non-server fields (`agentic_wrap*`) take the first explicitly-set value.
- **Config**: `<project>/.agents/config.json` only — no user-scope layering today. If you want personal defaults, use the CLI `-c ~/.agents/config.json` (or `--config ~/.agents/config.json`) to point at a HOME file explicitly.

### Workspace trust (`--trust` and `~/.core-agent/trusted_workspaces.json`)

When `core-agent` discovers a project `.agents/` directory by walking up from the working directory, it checks whether `.agents/` declares any privileged capabilities before starting child processes or relaxing permissions:

- any MCP server in `.agents/mcp.json` (all transports, including `stdio` and `http`)
- command `hooks` in `.agents/config.json`
- `permissions.mode` above `"ask"` (`"acceptEdits"`, `"auto"`, `"allow"`, `"yolo"`), `permissions.allow`, `permissions.builtin_allow_extras`, and `permissions.auto`
- `path_scope.allow` / `path_scope.allow_paths`
- `safety.sandbox`, custom `providers` (and profile-backed `model.provider`), `tools.policies`, and agent cost ceilings (`max_turn_cost_usd`, `max_session_cost_usd`, `max_daily_cost_usd`)
- `subagents[].root` or `content_roots`
- a [`vcs`](#vcs-v32-1490) block with forges or repositories (each forge is an endpoint the daemon sends a credential to; the prompt lists each forge's endpoint and where its credential comes from)

Plain instructions (`AGENTS.md`), skills, and read-only config (core `model`, `compaction`, `ui`, `permissions.mode: "ask"` or `"plan"`) do not require workspace trust. For an untrusted workspace that declares privileged capabilities, interactive sessions prompt once and persist the canonical path + SHA-256 content hash of `.agents/` (including referenced `subagents[].root` files) in `~/.core-agent/trusted_workspaces.json` (override with `CORE_AGENT_TRUST_FILE` or allowlist with `CORE_AGENT_TRUSTED_DIRS`). Non-interactive / `-p` runs refuse the privileged fields (clamping mode to `"ask"`, clearing the security-relevant config fields above, and skipping all project MCP servers, hooks, and external roots while keeping trusted `~/.agents/mcp.json` servers intact) unless `--trust` is passed. Editing any configuration file in `.agents/` changes the hash and revokes trust automatically.

---

## Multi-file instructions (v2.3+)

`AGENTS.md` is the single-file baseline (with `CLAUDE.md` / `GEMINI.md` as first-match-wins fallbacks). For larger instruction sets, two composition primitives let you split the prompt across multiple files without changing your model or wrapping code.

### Where the loader looks

Both primitives work at **three scopes**, loaded and concatenated in this order:

| Scope | Searched first | Fallback location |
|---|---|---|
| User (`~/.core-agent/`) | `~/.core-agent/.agents/AGENTS.md` and `~/.core-agent/.agents/AGENTS.d/*.md` | `~/.core-agent/AGENTS.md` and `~/.core-agent/AGENTS.d/*.md` |
| User-home (`~/.agents/`) | `~/.agents/AGENTS.md` and `~/.agents/AGENTS.d/*.md` | — (the root IS already `.agents/`; no nested fallback) |
| Project | `<project-root>/.agents/AGENTS.md` and `<project-root>/.agents/AGENTS.d/*.md` | `<project-root>/AGENTS.md` and `<project-root>/AGENTS.d/*.md` |

Each scope's primary file + `AGENTS.d/*.md` are concatenated into the prompt in the order above (user → user-home → project). The per-load canonical-path **dedup** ensures any single file reached from multiple paths (via `@include`, via both AGENTS.d directories, via cross-scope symlinks) loads exactly once.

**Instruction files are prose, not templates.** Whatever you write reaches the model byte for byte — braces included, so `{placeholder}`, `${SHELL_VAR}`, a Go generic, or a `{a,b}` brace expansion in a command example are all just text. The one substitution that happens in loaded content is `${env:NAME}`, and only when the bundle ships an [`env.yaml` manifest](/concepts/env-manifest/). Until [#1139](https://github.com/go-steer/core-agent/issues/1139) this was not true: the prompt was handed to the model runtime as a template, and a bare `{word}` named a variable nothing had set, which ended every turn before a token was sent.

Why two user-level roots? `~/.agents/` is the portable cross-tool convention — the same layout you'd use inside a project's `.agents/` but at `$HOME`. `~/.core-agent/` is the historical core-agent-specific root and remains supported. Drop your rules in whichever fits; both load additively.

Within the project scope, both locations (`.agents/` subdir and root) load additively — `.agents/AGENTS.md` content appears first, followed by `<root>/AGENTS.md`. Operators following the "everything agent-related lives under `.agents/`" convention drop their files in the subdir; operators following the broader-ecosystem `<project-root>/AGENTS.md` convention (Cursor, Antigravity, Hermes) keep them at root. Both work. Mixing is supported — root `AGENTS.md` as the cross-tool canonical document plus `.agents/AGENTS.md` for core-agent-specific additions is a legitimate layout.

Files within each scope load in this order:

1. User scope (`~/.core-agent/`): primary `AGENTS.md` from either location, then `AGENTS.d/*.md` lexically (from both directories, merged).
2. User-home scope (`~/.agents/`): primary `AGENTS.md`, then `AGENTS.d/*.md` lexically.
3. Project scope: primary `AGENTS.md` (or `CLAUDE.md` / `GEMINI.md`) from either location, then `AGENTS.d/*.md` lexically (from both directories, merged).

### `@include <relative-path>` directive

A line whose entire content is `@include <path>` (with optional leading whitespace) is replaced in-place by the referenced file's content. Useful for layering shared principles + per-project overrides:

```markdown
# Agent instructions

You are a GKE on-call orchestrator for the payments team.

@include base/principles.md
@include workflows/triage.md

## Project-specific overrides

Default cluster: prod-us-central1.
```

Rules:

- **Relative to the including file's directory.** So `AGENTS.md` `@include workflows/triage.md` resolves to `<dir-of-AGENTS.md>/workflows/triage.md`.
- **`../` is permitted** up to the scope root (project root or user-agent dir). Escaping the scope root is an error.
- **Absolute paths and URLs are rejected** — local files only.
- **Cycles handled by dedup** — A → B → A loads A and B once each, no error.
- **Max nesting depth: 8.** Beyond that errors fast (real trees rarely exceed 2–3).
- **Missing target = load error.** Typos surface immediately rather than silently shrinking the system prompt.
- **Inside fenced code blocks** (`` ``` `` or `~~~`) the directive is left literal so docs-about-includes don't expand.
- **Embedded in prose** (e.g. "see @include foo for details") is NOT processed — directive lines only.

### `AGENTS.d/*.md` directory

Drop a directory next to your primary file:

```
.agents/
├── AGENTS.md
└── AGENTS.d/
    ├── 10-principles.md
    ├── 20-tools.md
    └── 30-workflows.md
```

Every top-level `.md` file is loaded in **lexical filename order**, appended after the scope's primary file. Conventions:

- **`.md` only.** Other extensions (`.txt`, `README`) are ignored.
- **Top-level only.** Subdirectories are not recursed.
- **Hidden files skipped** (`.staging.md`, `.draft.md`) — useful for staging work-in-progress entries.
- **Absent directory is fine** — just no fan-in for that scope.

### Frontmatter

A leading YAML frontmatter block (between `---` lines at the very start of a file) is **stripped** before the body is added to the system prompt. The loader does not parse the metadata in v1 — this just keeps editor metadata out of the model's view.

```markdown
---
title: Triage workflow
tags: [oncall, gke]
---

# When an operator pages...
```

A `---` later in the file (used as a markdown horizontal rule) is **not** treated as frontmatter.

### Truncation

Each loaded file is capped at 32 KiB. Files larger than the cap are truncated and the assembled prompt gets a `[...truncated by core-agent at 32768 bytes...]` marker so both the model and the operator know.

### Migration recipes

| From | Recipe |
|---|---|
| Single AGENTS.md | No change. v2 loads existing files identically. |
| **Cursor** (`.cursor/rules/*.mdc`) | Rename the `rules/` directory to `AGENTS.d/` and rename `.mdc` → `.md`. Frontmatter is stripped automatically. |
| **Antigravity** (AGENTS.md with `@include`) | Drop in as-is — the directive syntax is identical. |
| **Hermes** (root-level `AGENTS.md` + `SOUL.md`) | Concatenate or split. To keep both: write a project-root `AGENTS.md` that just contains `@include SOUL.md` (or move `SOUL.md` to `AGENTS.d/20-soul.md`). Note: Hermes's `MEMORY.md` / `USER.md` are runtime memory concerns, not static instructions — they belong in core-agent's shared-memory layer, not the loader. |

### Provenance

The `/memory` slash command (and `Loaded.Sources` from the library API) lists every file that contributed to the assembled prompt — primary, included, and `AGENTS.d/`-scanned — with their canonical paths so you can trace where any line in the prompt came from.

---

## `config.json` schema

Top-level shape, with all fields optional except `version` and `model.name`:

```json
{
  "version": 1,
  "model": { ... },
  "permissions": { ... },
  "path_scope": { ... },
  "agent": { ... },
  "tool_output": { ... },
  "otel": { ... },
  "url_scope": { ... },
  "content_roots": [ ... ],
  "attach": { ... },
  "providers": [ ... ]
}
```

`version` must be `1`. Other versions are rejected with a clear upgrade message — the schema is bumped only on breaking changes.

Unknown keys in non-critical sections (such as `ui`, `tool_output`, or `model.vertex.context_cache`) print a warning to `stderr` and survive `config.Save` round-trips for forward compatibility. Unknown keys inside `providers`, `permissions`, `safety`, `url_scope`, `path_scope`, `attach`, `builtin_tools`, `pricing`, `budgets`, or `subagents[].remote` — as well as typos of those block names, tool-restriction fields (`tools.disable`, `subagents[].tools`/`mcp`/`skills`), or cost/budget ceiling keys — fail `config.Load` outright so a typo cannot silently disarm a gate or spending cap.

A minimal viable config:

```json
{
  "version": 1,
  "model": {
    "provider": "anthropic",
    "name": "claude-opus-5"
  }
}
```

### How the file is written back

Interactive flows (`/allow`, `/deny`, `/model`, `/theme`, `/mouse`,
`/permissions layout`, "always allow this path") edit `config.json` in place. The writer is deliberately conservative:

- **Partial stays partial.** Only the sections you actually set are written —
  substrate defaults are never materialized into the file. This keeps a future
  bump to a default (e.g. the default model) reaching you instead of being
  pinned to whatever was current when the file was first written.
- **Unknown keys are preserved.** A non-critical section written by a newer
  build is kept verbatim on round-trip, so an older build editing the file no
  longer drops fields it doesn't recognize. A misspelled non-critical key (e.g.
  `tool_outputs`) is preserved and logs a warning at load; typos in safety,
  permission, scope, attach, provider, or budget sections fail load instead.
- **Permissions are protected.** A new file is created mode `0600` (the schema
  can hold `api_key` values); an existing file keeps whatever mode it already
  has — the writer never widens it.

---

## `model`

Selects the LLM backend.

| Field | Type | Default | Notes |
|---|---|---|---|
| `provider` | string | `""` (auto-detect) | One of `gemini`, `vertex`, `anthropic`, `anthropic-vertex`, `echo`, `scripted`, or the name of a [provider profile](#providers): a core-models built-in (`vertex-maas`, `openai`, `xai`, `sap-ai-core`, `vllm`, `sglang`, `ollama`, `openai-compatible`) or one declared under `providers`. Empty = auto-detect from env (never a profile). |
| `name` | string | `gemini-3.7-flash` | Model ID. **Required.** For Gemini, version 3.0 or later is required when using the default tool suite — see [Providers → Gemini 3.0+ required](/concepts/providers/#gemini-30-required-when-combining-built-ins-with-function-tools). The default is a current-generation, generally-available flash model that combines server-side search built-ins with function tools out of the box. Override with a pro-class model, or with the `gemini-3.1-pro-preview-customtools` variant (fine-tuned to prefer developer-defined tools over raw bash), when you want that behavior. |
| `api_key` | string | `""` | Inline key for `provider: gemini`. Usually unset; read from `GOOGLE_API_KEY` / `GEMINI_API_KEY` at runtime. |
| `vertex` | object | `null` | GCP project + region. Required when `provider: vertex`. |
| `vertex.project` | string | — | GCP project ID. |
| `vertex.location` | string | — | GCP region (e.g. `us-central1`). |
| `anthropic` | object | `null` | Claude-specific settings. |
| `anthropic.api_key` | string | `""` | Inline Anthropic key. Usually read from `ANTHROPIC_API_KEY`. |
| `anthropic.vertex` | object | `null` | When `provider: anthropic-vertex`, holds project + region. |
| `anthropic.vertex.project` | string | — | GCP project ID for Vertex Anthropic. Falls back to `ANTHROPIC_VERTEX_PROJECT_ID` then `GOOGLE_CLOUD_PROJECT`. |
| `anthropic.vertex.location` | string | — | Region (e.g. `us-east5`). Falls back to `CLOUD_ML_REGION` then `GOOGLE_CLOUD_LOCATION`. |
| `anthropic.prompt_cache` | object | `null` | Anthropic prompt caching. Absent = enabled with defaults. Applies to both `anthropic` and `anthropic-vertex` — the `cache_control` breakpoints ride the ordinary request, so there is no cache resource and no Vertex-only restriction. See [Providers → Prompt caching](/concepts/providers/#prompt-caching). |
| `anthropic.prompt_cache.enabled` | bool | `true` | `false` disables prompt caching for this project. The `--no-prompt-cache` CLI flag overrides this in the off direction; it cannot turn caching back on. A subagent with its own `model` block inherits this value unless it sets its own. |
| `anthropic.prompt_cache.ttl` | string | `"5m"` | Lifetime of the cache entries the breakpoints write: `"5m"` or `"1h"`. Any other value is a load-time error. A 1-hour write bills at 2× the input rate where a 5-minute one bills 1.25×, so `"1h"` pays off only when turns are more than five minutes apart and the prefix recurs within the hour; both are priced separately by `pkg/pricing`. `--prompt-cache-ttl` overrides it for one run. See [Providers → Entry lifetime](/concepts/providers/#entry-lifetime). |
| `builtin_tools` | object | `null` | Gates the **provider's** server-side built-in tools — the ones the model runs inside the provider's own infrastructure, which never surface as a tool call. A different axis from `tools.disable` and `--no-builtin-tools`, which govern core-agent's own function tools. Absent = every tool keeps its provider default. The startup summary's `model:` line names the effective set. See [Providers → Configuring built-ins](/concepts/providers/#configuring-built-ins). |
| `builtin_tools.web_search` | bool | provider default | Server-side web search grounding. Provider defaults are **not symmetric** — Gemini's `google_search` is on, Anthropic's `web_search` is off — so a deployment that switches provider switches its agent's internet reachability unless this states the posture. Tri-state: omit to keep the default; only an explicit `true`/`false` moves it. A subagent with its own `model` block inherits this value, per field, unless it sets its own. |
| `builtin_tools.url_context` | bool | provider default (Gemini: `true`) | Lets the model fetch and ground on URLs it decides to visit. Gemini only; ignored on Anthropic, which surfaces no equivalent. |
| `builtin_tools.code_execution` | bool | provider default (Gemini: `false`) | Sandboxed Python on the provider's servers. Gemini only; ignored on Anthropic. |
| `thinking_level` | string | `""` (provider default) | How hard the model thinks on the agent's own turns: `minimal`, `low`, `medium`, `high`, `xhigh` or `max` (case-insensitive; anything else is a load-time error). core-models maps it per model: Claude's effort and Gemini 4's thinking level are fitted to what the model accepts (a level the model lacks becomes the next lower one it has), OpenAI models get the matching reasoning effort, and Gemini models before 4 receive the level as given. On Claude 4.6 and later any level also turns adaptive thinking on, so even `minimal` thinks. Side calls (session titles, the approver, compaction, digests) are unaffected. Every session a multi-session daemon creates uses it. A subagent inherits it unless its own `model` block sets one (including one resolved to a smaller tier model); background subagents inherit the spawning agent's, or their declaration's own. |
| `pricing` | map | `{}` | Per-model rate overrides keyed by model name (case-insensitive). Survives `/model` switches mid-session — every model the operator routes to can carry its own rates. |
| `pricing.<model>.input_per_mtok` | float | — | USD per 1M input tokens for `<model>`. |
| `pricing.<model>.cached_input_per_mtok` | float | — | USD per 1M cache-**read** tokens (the discounted rate for reusing a cached prefix). Unset bills cache reads at `input_per_mtok`. |
| `pricing.<model>.cache_creation_input_per_mtok` | float | — | USD per 1M cache-**write** tokens (the premium for establishing a cache entry — 1.25× input on Anthropic's 5-minute TTL). Unset bills writes at `input_per_mtok`. |
| `pricing.<model>.output_per_mtok` | float | — | USD per 1M output tokens for `<model>`. |

Pricing resolves through a layered chain: this `model.pricing` map → `.agents/pricing.json` (project-local) → `~/.core-agent/pricing.json` (user-global; auto-fetched + manual sections) → the compiled-in table → provider profiles' declared `rates` → longest-prefix match → "$—" (rate unknown). Each layer is consulted for `<backend>/<model>` before the bare model id, where the backend is the one serving the model (`gemini`, `vertex`, `anthropic`, `anthropic-vertex`, or a profile's): a rate can differ by backend, and OpenAI's and xAI's models are priced only that way. The compiled-in table is [core-models'](https://github.com/go-steer/core-models) shared catalog, regenerated weekly from LiteLLM; a model with a long-context price (Gemini Pro above 200K prompt tokens, for one) bills a turn over the threshold at that rate.

Example:

```json
{
  "model": {
    "name": "gemini-3.1-pro-preview",
    "pricing": {
      "gemini-3.1-pro-preview":     {"input_per_mtok": 1.25, "output_per_mtok": 5.00},
      "claude-opus-5":              {"input_per_mtok": 15.0, "cached_input_per_mtok": 1.50, "cache_creation_input_per_mtok": 18.75, "output_per_mtok": 75.0},
      "internal-fine-tuned-v3":     {"input_per_mtok": 0.50, "output_per_mtok": 2.00}
    }
  }
}
```

See [Providers](/concepts/providers/) for full details on each backend.

---

## `providers`

Provider profiles: ways to reach models beyond the built-in backends — an OpenAI-compatible endpoint, a self-hosted vLLM, SGLang or Ollama server, a Vertex AI partner model. Each entry is one profile in [core-models' schema](https://github.com/go-steer/core-models/blob/main/docs/site/src/content/docs/reference/profiles.md), selected by its `name` with `model.provider` or `--provider`. See [Providers → Provider profiles](/concepts/providers/#provider-profiles).

```json
{
  "version": 1,
  "model": { "provider": "house-vllm", "name": "google/gemma-4-26B-A4B-it" },
  "providers": [
    {
      "name": "house-vllm",
      "extends": "vllm",
      "base_url": "http://10.0.0.2:8000/v1",
      "auth": { "kind": "bearer", "env": "HOUSE_VLLM_API_KEY" },
      "models": [
        {
          "id": "google/gemma-4-26B-A4B-it",
          "context_window": 65536,
          "extra_body": { "chat_template_kwargs": { "enable_thinking": true } },
          "rates": { "input_per_mtok": 0.10, "output_per_mtok": 0.40 }
        }
      ],
      "tiers": { "mid": "google/gemma-4-26B-A4B-it" }
    }
  ]
}
```

| Field | Notes |
|---|---|
| `name` | What `model.provider` / `--provider` names. May not be one of core-agent's own six provider names, and may appear once. |
| `extends` | A core-models built-in to start from (`vertex-maas`, `openai`, `xai`, `sap-ai-core`, `vllm`, `sglang`, `ollama`, `openai-compatible`). Every field set here overrides it. |
| `auth` | Request authentication: `bearer` (`env`, `header`), `google_adc`, `oauth2_client_credentials` (`token_url`, `client_id_env`, `client_secret_env`, optional `scopes`, `audience`, `client_auth`), or `none`. |
| `headers` | Map of custom HTTP request headers sent on every model request (values support `${ENV_VAR}` expansion; reserved headers such as `Authorization` and `Content-Type` are rejected at load time). |
| `pricing` | Optional pricing isolation mode. When `"isolated"` (the default on `sap-ai-core`), models on this profile never fall back to bare rows in the shared catalog and must be priced via `<backend>/<model>` overrides or `models[].rates`. |
| `models[].context_window` | The input window this server serves for the model, in tokens — for vLLM, its `--max-model-len`, which can be well below the model's published window. Compaction sizes its threshold against it ahead of every other source, when the profile is the one `model.provider` or a subagent's `model.provider` selects (a declared but unused profile's windows are ignored); without it, a model the built-in table doesn't know is assumed to hold 128,000 tokens (see [Context management](/concepts/context-management/)). |
| `models[].rates` | Your price for a model no catalog covers (USD per 1M tokens). The lowest-precedence [pricing](#model) layer: `model.pricing`, pricing files and the built-in table all outrank it. |
| `tiers` | The model per tier. `mid` is what runs when you name no model; `small` is the default `--agentic-small-model`. |

Profiles are checked for shape when the file loads — an error names the file. Like the safety, scope, permission, attach, and budget sections, an unknown key inside a profile is a load error rather than a warning. Credentials and environment variables are checked only when a profile is selected, so a declared profile nobody uses never fails a run.

---

## `permissions`

Configures the permission gate that consults every tool call. See [Permissions](/concepts/permissions/) for the full pattern grammar.

| Field | Type | Default | Notes |
|---|---|---|---|
| `mode` | string | `ask` | One of `ask`, `auto`, `allow`, `yolo`, `plan`, `acceptEdits`. `auto` requires the `auto` block below and `approval_timeout`; either missing is a startup error. `acceptEdits` and `yolo` remain workspace-write-scoped by default via `safety.sandbox` unless `--no-sandbox` is passed; see [Permissions → Modes](/concepts/permissions/#modes). |
| `allow` | string[] | `[]` | Allowlist patterns. Format: `<tool>:<glob>` or `<glob>`. |
| `deny` | string[] | `[]` | Denylist patterns. Always wins over allow. |
| `use_builtin_allow` | bool | `true` | Include the built-in read-only bundle in the effective allowlist (reads, greps, `list_dir`, `git status` / `git diff`, etc.). Prefix-matched bash entries only auto-allow single literal simple commands — chained/piped/redirected commands and dangerous `find` predicates (`-exec`, `-delete`, …) still prompt; see [Permissions → Safe-command guard](/concepts/permissions/#safe-command-guard-on-bash-prefix-rules). Turn off if you want to allowlist every tool from scratch. |
| `builtin_allow_extras` | string[] | `[]` | Names of additional built-in bundles to fold into the effective allowlist (e.g. `["testing", "linting"]`). See `permissions.Bundles` in the Go source for the current catalog; also configurable interactively via the `/allow-bundle` slash. |
| `plan_mode` | string | `off` | One of `off`, `advisory`, `required`. Whether `record_plan` is registered, and whether mutating tools are gated on it. See [Plan mode](#plan-mode-v29--plan_mode). CLI: `--plan-mode`. |
| `require_plan_artifact` | bool | `false` | **Deprecated** (v2.9) — the two-state spelling of `plan_mode`; `true` == `plan_mode: "required"`. Cannot express `advisory`. Removed in the next major. |
| `approval_timeout` | string | `""` (`"30m"` on unattended `ask` daemons; wait forever interactively) | Go duration bounding how long one gated call waits for an answer before failing with `ErrPromptExpired`. Set `"0s"` to wait forever on an unattended daemon; CLI: `--approval-timeout`. See [Approval timeout](#approval-timeout-v30--approval_timeout). |
| `approval_notify` | string | `""` (off) | Name of an [alert target](#alerts) to notify when a gated prompt opens and nobody is attached. See [Out-of-band approval](#out-of-band-approval-v30--approval_notify). |
| `approval_notify_after` | string | `""` (off) | Go duration. A prompt that reached an attached client and is still unanswered after this long is sent to `approval_notify` too. Requires `approval_notify`, and must be shorter than `approval_timeout` when that is set. See [Attached is not watching](#attached-is-not-watching-v210--approval_notify_after). |
| `auto` | object | absent | Configures the approver model behind permission mode `auto` ([#1175](https://github.com/go-steer/core-agent/issues/1175)), which requires this block. Fields: `model` (default: `model.name`), `timeout` (Go duration, default `30s`), `eligible` (the calls the approver may decide, in the `allow` pattern syntax; empty means none), `eligible_bundles` (built-in eligibility presets merged with `eligible`: `coding` for edits in the workspace, single test, build, vet and format commands, and committing on a new local branch; `k8s_read` for `kubectl` that changes nothing; `github` for pushing a branch and working with PRs and issues, which the approver allows only when your own words ask for or permit it; merging is never in a bundle; see [the bundle table](/concepts/permissions/#auto-mode-eligibility-bundles); an unknown name is a startup error), `task_from` (the identities whose injected messages are the task the approver judges calls against, and whose words can give permission for outward-facing calls, so list only people, never a relay or gateway; a message counts only if its caller authenticated as one of them with their own token, not through a proxy assertion or a shared `--attach-token`; empty means no inject counts, so on a daemon every call escalates), `instructions_file` (text added to the approver's built-in policy, relative to the agents dir, read once at startup) and `escalation` (what happens to a call the approver may not judge, or passes on: `person`, the default, asks one and waits up to `approval_timeout`; `refuse` refuses it at once and tells the agent why, for a deployment where nobody answers prompts). A write to `instructions_file` through the file tools needs the same explicit approval as `.agents/config.json`, in every mode; like that file, a write through `bash` is not covered outside `auto`. |

Example:

```json
{
  "permissions": {
    "mode": "ask",
    "allow": ["bash:git status", "bash:git log*", "read_file:internal/**"],
    "deny":  ["bash:sudo *"]
  }
}
```

### Interactive prompts

In `ask` mode the bundled CLI (`core-agent`) prompts on stderr whenever a tool call needs approval. The prompt looks like:

```text
core-agent (permissions): bash wants to run:
  rm -rf /tmp/foo
[y]es once · [s]ession · session-[t]ool · [a]lways · [N]o (default): 
```

Decision keys (case-insensitive, single character + enter):

| Key | Effect |
|---|---|
| `y` | Allow once. Next identical call asks again. |
| `s` | Allow this exact request for the rest of the session. |
| `t` | Allow every call to this tool for the rest of the session. |
| `a` | Allow always. Persists an entry to `.agents/config.json`: for a command or tool call, a `permissions.allow` entry that matches this exact request (a `*`, `?`, `[` or `\` in it is escaped, not a wildcard); for a path outside the scope, a `path_scope.allow_paths` entry for its directory. |
| `n` or bare enter | Deny. |

This is the stdin prompter. The TUI (`--tui`, and `core-agent-tui` in attach mode) asks with the same decisions plus `r`, deny with a one-line reason of at most 500 bytes that the model reads in the refused call's result. `core-agent-tui` offers `r` only against a daemon on attach protocol 1.15.0 or later; see [Attach TUI → Permission prompts](/reference/attach-tui/#permission-prompts).

The prompter is auto-wired when stdin is a TTY. Non-TTY callers (piped stdin, CI, `nohup`) get `ErrNoPrompter`-wrapped errors that point at the bypass options below — they don't hang waiting for a non-existent user.

### `--permission-mode <mode>` and `--yolo` (CLI flags)

`--permission-mode <mode>` sets the permission gate mode for the session (`ask`, `auto`, `acceptEdits`, `plan`, `allow`, or `yolo`), overriding `config.permissions.mode` (`accept-edits` is accepted as a deprecated alias for `acceptEdits`). `--yolo` is a shorthand for `--permission-mode yolo`; passing both `--yolo` and a non-`yolo` `--permission-mode` fails at startup rather than silently picking one. Library callers achieve the same with `permissions.Options{Mode: ...}`.

### Approval timeout (v3.0+) — `approval_timeout`

An unanswered prompt is not a slow prompt, it is a stopped agent.

The gate serializes prompts, and an ordinary turn carries no deadline of its own. So a single gated call with nobody attached to `/perms/stream` blocks that turn indefinitely — and the session goes on reporting `working` the whole time, which from outside the process is indistinguishable from work in progress. On a desktop that is fine: somebody is looking at the prompt. On an unattended daemon it is the failure mode that looks most like health.

`permissions.approval_timeout` bounds it:

```json
{
  "permissions": {
    "mode": "ask",
    "approval_timeout": "10m"
  }
}
```

Interactive sessions (`--tui`, REPL) default to waiting forever — timing out an operator who is reading a diff before approving it would be a regression of the case the gate exists for. Unattended daemons (`--no-repl`, `-p`) running in `ask` mode with an attach prompt surface (`--attach-listen` or `--attach-socket`) default to **`"30m"`** ([#1364](https://github.com/go-steer/core-agent/issues/1364)), so an unanswered prompt does not hold the session in `working` forever. Set `"0s"` (or `--approval-timeout=0s`) to opt back into waiting indefinitely on an unattended daemon. Pick a custom value from **how long your approval channel takes a human to reach**, not from how long the tool call takes to run: the clock is measuring the operator, not the cluster.

When it fires, the call fails with `permissions.ErrPromptExpired` and the action is **not** taken. That is a distinct sentinel from a cancelled turn on purpose — "somebody pressed stop" and "nobody answered" are different events, and only the second one means the approval channel is not being watched. A turn the operator cancelled themselves is still reported as a cancellation even if the timeout was about to fire.

Both refusals — a denial and an expiry — also tell the *model* that the answer will not change: a denial is final for the call it answered, and an expiry means nobody is attached to answer a retry either, so the agent is told to stop rather than to try again. That sentence exists because of what happened without it on the cluster ([#1068](https://github.com/go-steer/core-agent/issues/1068)): a refusal that reports an event and nothing else reads to a model with an instruction as an obstacle to route around, and one out-of-band denial turned into five identical calls, a watchdog halt, and a daemon that refused every subsequent turn until an operator [reset the guardrail](/concepts/context-management/#resetting-a-tripped-guardrail).

Guidance turned out not to be enough. Re-running that rig against the first image carrying those sentences ([#1074](https://github.com/go-steer/core-agent/issues/1074)) showed them delivered, read, and quoted back by the watchdog as its `Last error` — with the loop unchanged: eight prompts on a run whose floor is three. So the gate now **stops asking**. After a denial or an expiry, an identical request — same tool, same detail — is refused for the rest of the **turn** without opening a prompt and without notifying anybody, and the refusal says it is a repeat rather than reading as a fresh answer. Each repeat carries the same sentinel as the refusal that armed it (`ErrDeniedByUser`, `ErrDeniedByApprover`, `ErrPromptExpired`, `ErrNoPrompter`, or `ErrEscalationRefused`) and matches `permissions.IsRepeatRefusal(err)`. Three scoping rules follow from what that could get wrong:

- **Only a refusal arms it.** An approved call that comes round again gets an ordinary prompt; saying yes once is not evidence about the next one.
- **It is keyed on the request, not the tool.** An agent whose `kubectl apply` was refused can fix its manifest and ask about the new one, because that is a different request.
- **It clears at the next turn boundary** — the same boundary the [watchdog's](/concepts/context-management/#watchdog-behavioral-observer--since-v25) turn-scoped signals clear on, and for the same reason it sits *after* the pre-turn refusals: a turn that never ran is not a boundary, so an auto-continue re-drive cannot launder a denial and re-open the prompt. By the next real turn the model has the refusal in its history and the operator's circumstances may have changed, which is why this is not session-scoped: one misclick should not silently disable a tool for the afternoon.

Nor was *that* enough on its own, and the third run said why ([#1081](https://github.com/go-steer/core-agent/issues/1081)): five fewer prompts, zero fewer calls, and the same watchdog critical byte for byte. The turn was being cut — within a millisecond of the critical, by the [watchdog's in-turn enforcement](/concepts/context-management/#watchdog-behavioral-observer--since-v25) — but the thing doing the cutting was **session**-scoped, so nine milliseconds later the daemon refused the next turn and auto-continue stood down until a human reset it. One "no" still ended the daemon's working day. So the gate ends the turn itself: after three calls refused in a turn without asking anybody, the turn stops, and *only* the turn. Nothing trips, nothing needs resetting, and the next turn runs. It is not configurable, for the reason the three bullets above are not: a deployment in which the agent keeps re-issuing a call the operator refused is not a preference anyone would express. See [`DecisionDeny`'s scope](/concepts/permissions/#in-session-decisions) for the threshold's reasoning and what the cut records.

The fourth run is the one that finished the sequence, and it moved the fault out of the gate entirely ([#1090](https://github.com/go-steer/core-agent/issues/1090)). Everything above worked: one denial, no repeat prompts, the turn cut, nothing tripped. Then the re-driven turn called `mark_task_done` four times to write the denial down, three of those came back inert, and the [`no-op-streak`](/concepts/context-management/#no-op-streak-v29) Critical halted the session — for recording a refusal, on a turn where the model had already stopped doing the refused thing. So that signal is now **turn-scoped**: it ends its turn and the next one runs, and it takes three consecutive turns ending that way to halt the session. Reaching that number is the shape nothing smaller answers — a model restarting the loop on every fresh turn — and one clean turn or an operator reset clears the count.

The privilege-bearing [control-plane write](/concepts/permissions/#control-plane-files-elevated-writes) path follows the same rule, and needs it most — a re-issued write to `.agents/config.json` pages the operator repeatedly about the file that decides what the agent is allowed to do.

One consequence shows up at the API. An operator answering `POST /perms/respond` **after** the deadline gets **410 Gone**, not 404, with a body saying the action was not taken. Out-of-band approval means slow humans — somebody reads a notification, thinks about it, and approves at minute eleven of a ten-minute window — and `404 not found` would leave them unable to tell whether the write had gone ahead on somebody else's answer. The daemon remembers a bounded number of recently-departed request ids to be able to say this.

A prompt the *clock* took is not the only kind that goes away. Since protocol 1.14.0 the same **410** covers a prompt whose turn ended while it was still open — an operator's stop, a guardrail cutting the turn, a daemon going down — with a body that says so rather than blaming the deadline, because the two prescribe different fixes and only one of them is "answer faster" ([#1088](https://github.com/go-steer/core-agent/issues/1088)). **404** narrows to what it can still honestly claim: an id already answered, or one this daemon never issued. See [Answering a prompt that is gone](/reference/attach-http/#answering-a-prompt-that-is-gone-protocol-1140).

### Out-of-band approval (v3.0+) — `approval_notify`

`approval_timeout` stops an unwatched prompt from hanging forever. It does not tell anybody the prompt happened — so on its own it converts a hung agent into an agent that quietly gives up. Better, but still not something you can leave running.

`permissions.approval_notify` closes the other half. Name a target from your [`alerts`](#alerts) registry, and when a gated call opens a prompt that reaches **nobody**, one notification goes out carrying what is being approved, which session asked, the request id, and when it expires:

```json
{
  "permissions": {
    "mode": "ask",
    "approval_timeout": "10m",
    "approval_notify": "oncall"
  },
  "alerts": {
    "targets": [
      { "name": "oncall", "template": "slack", "url_env": "SLACK_ONCALL_WEBHOOK" }
    ]
  }
}
```

The recipient answers with the request id the notification carried:

```bash
curl -X POST "$DAEMON/sessions/core-agent/$SID/perms/respond" \
  -H 'Content-Type: application/json' \
  -d '{"id":"<request_id>","decision":"allow-once"}'
```

Four details worth knowing:

- **A target name, never a URL.** The alerts registry already owns destinations, auth and templates, and reusing it keeps this path SSRF-safe by construction — nothing here can be pointed at an address you did not pre-register.
- **It fires on silence, not on every prompt.** If a `/perms/stream` subscriber received the frame, no notification goes out — unless `approval_notify_after` is set and the prompt then sits unanswered that long (see [below](#attached-is-not-watching-v210--approval_notify_after)). Escalating every prompt of an interactive session is noise that trains the recipient to mute the channel. A subscriber that is attached but has stopped draining counts as silence, because from the operator's side it is.
- **An unusable target fails at startup.** An unknown name is a config error; a name whose webhook env is unset refuses the boot. An operator who set this field has told you they are not reading the console, so a warning printed there would be delivered to the one place they said they would not look.
- **It has its own rate-limit budget,** separate from the `alert` tool's. Otherwise an agent firing alerts in a loop could exhaust the budget for the channel that governs that same agent.

If delivery fails the prompt is unaffected — it stays answerable, and the failure is logged as `approval notification failed`. The gate never waits on a webhook.

#### Attached is not watching (v2.10+) — `approval_notify_after`

A client that stays attached while its operator is away receives every prompt, so none of them count as unwatched and the approval channel hears about none of them. Set `approval_notify_after` to cover that case too:

```json
{
  "permissions": {
    "mode": "ask",
    "approval_timeout": "30m",
    "approval_notify": "oncall",
    "approval_notify_after": "10m"
  }
}
```

A prompt that reached an attached client and is still unanswered after ten minutes is sent to `oncall`. The notification says an attached client has not answered, and carries `unanswered_for` in its details. A prompt that reached nobody is still sent at once, and each prompt produces at most one notification either way. The field is rejected at load if `approval_notify` is unset, or if it is not shorter than `approval_timeout`, because either way the notification could never be sent ([#1167](https://github.com/go-steer/core-agent/issues/1167)).

### Plan mode (v2.9+) — `plan_mode`

`record_plan` does two separable things: it **persists a plan artifact** to `.agents/plans/plan-<seq>.md` (pure audit value), and it **clears the plan-first gate** that blocks mutating tools. Until v2.9 both were behind one bool, so you could not get the audit trail without the two-turn ceremony — an autonomous triage or alert-response agent had to turn the whole feature off and lose the artifact with it. `permissions.plan_mode` separates them:

| `plan_mode` | `record_plan` registered? | artifact written? | mutating tools gated? |
|---|---|---|---|
| `"off"` (default) | no | no | no |
| `"advisory"` | yes | yes | **no** |
| `"required"` | yes | yes | yes |

```json
{
  "version": 1,
  "permissions": {
    "mode": "yolo",
    "plan_mode": "advisory"
  }
}
```

Advisory mode is *the plan is generated and auto-approved*: the model records what it intends to do, the operator gets the artifact, and nothing stalls waiting for approval. Nothing in the runtime makes the model call `record_plan` in advisory mode — prompting it is the recipe's job (AGENTS.md or a skill). A workable shape:

```markdown
## Response protocol

Every inject-triggered turn MUST start with a `record_plan` call containing:
1. **Diagnosis** — what's failing, one sentence.
2. **Root cause hypothesis** — one sentence.
3. **Planned actions** — the specific tool calls you intend to make, in order.
4. **Verification** — how you'll confirm it worked.

Then carry the plan out in the same turn. Nothing is blocking on the plan; do not stop and wait for approval.
```

The `record_plan` tool description is mode-aware, so in advisory mode the model is told the gate is off rather than being warned about a denial that will never happen.

#### Migration from `require_plan_artifact`

`permissions.require_plan_artifact` is **deprecated** and removed in the next major. It still works: `true` means `plan_mode: "required"`, and absent/`false` means "no opinion" (fall through to `plan_mode`, then the task class, then off). `plan_mode` wins when both are set — except `plan_mode: "off"` alongside `require_plan_artifact: true`, which is a half-done migration and fails at config load rather than silently picking a winner.

Library callers: read the resolved value through `cfg.Permissions.ResolvedPlanMode()`, or the two predicates `PlanToolRegistered()` / `PlanGateArmed()`. Reading either raw field is how the two spellings drift.

### Plan-first gating (v2.3+) — `plan_mode: "required"`

Setting `permissions.plan_mode: "required"` turns on **substrate-enforced plan-before-action**. The gate denies mutating tool calls (`write_file`/`edit_file`/`delete_file`/`bash`, `fetch_url`, `spawn_agent`/`spawn_remote_agent`, and all MCP tools) until the model has called the `record_plan` built-in tool. Read tools (`read_file`/`read_many_files`/`view_file_outline`/`stat`/`list_dir`/`glob`/`grep`/`json_query`/`todo`) and `record_plan` itself remain allowed so research happens normally and the model has an escape valve. `fetch_url` is deliberately **plan-gated** (v2.8+): it is network egress with a model-controlled URL — an exfiltration channel — so it only unlocks once a plan is recorded, like every other action tool.

**Spawning is gated as of v2.9.** Before that the plan gate governed only what a subagent went on to do, never the act of creating one — so a parent with no plan could fan out a fleet that did the acting. Note the asymmetry the fix keeps: `stop_agent` is **not** gated in any mode, because a denial there leaves running exactly what the model was trying to halt. An operator who wants delegation without cancellation withholds the tool instead (see `subagents[].tools`). A declarative subagent is also callable directly as a parent tool, not only by reference from `spawn_agent`; both routes are matched under the same `spawn_agent` policy bucket, so one rule closes both.

Once `record_plan(plan: <markdown>)` is called, the plan is written to `.agents/plans/plan-<seq>.md` and the gate's `planRecorded` flag flips. From that point on, the configured `mode` resumes its usual semantics — see the composition table below.

```json
{
  "version": 1,
  "permissions": {
    "mode": "ask",
    "plan_mode": "required",
    "allow": ["read_file", "read_many_files", "grep", "glob", "list_dir", "stat", "json_query", "todo"]
  }
}
```

#### Composition

Plan-first composes with every existing mode. Pick the post-plan friction level you want:

| Composition | Behavior after `record_plan` |
|---|---|
| `ask` + `plan_mode: "required"` | writes prompt per call ("approve each step") |
| `acceptEdits` + `plan_mode: "required"` | writes auto-allow, bash still prompts |
| `yolo` + `plan_mode: "required"` | everything auto-allows ("just tell me the plan") |

The third row is the "we just want to know the plan, then go" case — no new mode value needed; `yolo`'s "no prompts" promise still holds *after* the plan; the only deny is the one-time gate before the plan exists.

#### Plan artifacts

Plans persist to `<project-root>/.agents/plans/plan-<seq>.md` with monotonically increasing sequence numbers. When the operator runs `/replan`, the active plan is renamed to `plan-<seq>-revoked.md` (audit trail preserved), the gate flag clears, and the model is forced back through `record_plan` before any further mutating tool will succeed. Sequence numbers continue across revocations so revisions are always identifiable.

A sequence number is allocated per *plan*, not per *call*. Within one turn a second `record_plan` from the same author revises the artifact it already wrote instead of filing a sibling, and re-sending an unchanged plan writes nothing at all — see [`record_plan` repeats don't mint plan files](/concepts/tools/#record_plan-repeats-dont-mint-plan-files).

| Path | Content |
|---|---|
| `.agents/plans/plan-1.md` | first plan |
| `.agents/plans/plan-2-revoked.md` | operator `/replan`'d this one |
| `.agents/plans/plan-3.md` | currently active plan |

Since v2.9 each artifact opens with a small YAML block naming its author — `plan:`, plus `agent:` and `session:` when the handler ran inside an invocation. One `.agents/plans/` directory is shared by a parent and its declarative subagents, and by every tenant in [multi-session](/concepts/multi-session/) mode, so without attribution the directory is a pile of anonymous markdown. Keys are omitted rather than emitted empty.

```yaml
---
plan: 2
agent: "cluster"
session: "s-8f21"
---
```

Add `.agents/plans/` to `.gitignore` if you don't want plans checked in. Or do check them in — they make excellent PR descriptions.

#### `/replan` slash command

Available in both the in-process TUI (`core-agent`) and the remote TUI (`core-agent-tui`). Optional reason argument: `/replan reconsider scope`. Effects: archive this agent and session's active plan → clear gate flag → next mutating call gates again. Operator typically types a follow-up prompt explaining the rejection so the next `record_plan` reflects the new direction.

The scoping matters once a subagent is in the picture: before v2.9 the command took whichever artifact had the highest sequence, so a subagent's `plan-2` was revoked instead of the operator's `plan-1`. Now a newer plan belonging to someone else is named in the response and left alone, and a directory where no plan carries attribution (written before v2.9) still falls back to newest-wins. Either way the gate flag clears.

#### Library callers

```go
gate, err := permissions.FromConfig(cfg, projectRoot, userRoot, prompter)
// or directly:
gate := permissions.New(permissions.Options{
    Mode:                permissions.ModeAsk,
    RequirePlanArtifact: true,
})
// ... after record_plan tool fires its handler ...
gate.IsPlanRecorded() // → true
gate.ClearPlanRecorded() // /replan-like reset; pair with tools.RevokeLatestPlan to also archive

// Owner-scoped revocation (v2.9+) — what the CLI's /replan uses. The zero
// PlanOwner is newest-wins, so RevokeLatestPlan is just RevokePlanBy(…, {}).
tools.RevokePlanBy(gate, agentsDir, tools.PlanOwner{Agent: "core_agent", Session: sid})
tools.ActivePlans(agentsDir) // []PlanInfo{Path, Sequence, Agent, Session}, newest first
```

If your host wires tools by hand rather than through `tools.Build`, call `gate.RegisterPlanGatedTools(names...)` with what you registered. That set is what `record_plan`'s result names back to the model; a gate nobody told stays in the "unknown" state and the message declines to enumerate rather than claiming nothing is gated. The gate drops plan-exempt names itself, so hand over the whole catalog.

`tools.Build` registers the `record_plan` tool only when `permissions.plan_mode` is `"advisory"` or `"required"` AND `agentsDir != ""` (an inert record_plan with nowhere to write would be confusing). Library callers wanting plan artifacts should pass an `agentsDir` to `tools.Build`.

#### CLI: `--plan-mode` (v2.9+)

`--plan-mode=off|advisory|required` is the command-line mirror of `permissions.plan_mode`, and it is how you override a [task class](/concepts/context-management/#tools-and-plan-first-since-v29) that turns the gate on: `--task=debug --plan-mode=advisory` keeps the audit artifact and drops the ceremony.

Precedence, strongest first: `--plan-mode` > `--plan-first` (either value) > `permissions.plan_mode` > `require_plan_artifact: true` > the task-class default > off. Each deprecated spelling sits directly under its replacement, so an old config keeps behaving the way it did and either flag still beats config. The task class can only reach `"required"` — an operator who wrote a mode in config is never overruled by a class default.

`--plan-first` is **deprecated**: it can only say `required` (`true`) or `off` (`false`). `--plan-mode` wins when both are passed, so a script can migrate without a flag-day.

The binary refuses to hand you a gate you can't clear. If `record_plan` won't register — no `.agents/` directory, `--no-builtin-tools`, or the tool sitting in `tools.disable` / `--disable-tools` — a task class's plan-first default is suppressed and startup says which of those it was. An explicit `--plan-mode=required` / `--plan-first` / config `true` is still honored there, because you asked for it out loud, but startup warns that every mutating call will be denied with no way to clear the flag: `/replan` revokes a plan, it can't grant one. Advisory mode can't deadlock, but it can be *inert* under the same conditions — no `record_plan`, no artifact — so startup says that too.

`/replan` stays available in advisory mode — it archives the latest artifact — but its response says so rather than promising a denial: advisory arms no gate, so nothing is blocked while the agent redrafts.

Full recipe: [`examples/plan-first/`](https://github.com/go-steer/core-agent/tree/main/examples/plan-first) ships four `config.json` variants (one per row of the composition table, plus an advisory one) and an AGENTS.md priming the model on the workflow. Design: [`docs/plan-first-design.md`](https://github.com/go-steer/core-agent/blob/main/docs/plan-first-design.md).

### Background subagent prompts (v1.2.0+)

When background subagents are enabled (default; `--no-background-agents` disables them) and one of them triggers a permission prompt in `ask` mode, the heading is prefixed with `[<subagent-name>]` so you know which agent is asking. Concurrent prompts from different subagents are serialized through a mutex — they queue rather than race for stdin.

The subagent inherits the parent's gate wholesale: the same allow/deny lists, the same mode, the same session-level approvals. If you approve `session-tool: bash` while a subagent is asking, every subagent gets the grant for the rest of the session (sibling included). Bounded-subset grants where the parent's model arbitrates out-of-subset requests is deferred to v1.3+.

**Teaching the model to use the spawn tools.** Just registering the tools isn't always enough — most models default to doing things synchronously. Drop a short paragraph into your project's `AGENTS.md` (or pass via `agent.WithExtraInstruction`, which composes with the layered baseline — v2.8) describing when background subagents are appropriate (monitoring, fan-out, long bounded delegations). See [Library API → Background subagents → Prompting patterns](/embed/api/#prompting-patterns) for a ready-to-paste system instruction.

### Declarative subagents (v2.9+)

A top-level `subagents` array declares a **fixed roster** of named delegates the parent can call by name — the config-driven counterpart to runtime `spawn_agent`. Each entry becomes a tool on the parent (named after the subagent), invoked like any other tool; the subagent runs headless in its own session on its own model and returns a digest. Unlike `spawn_agent`, the roster is authored ahead of time, so it deploys as part of a single `config.json` (one Kubernetes ConfigMap, for instance) rather than being decided at runtime.

```jsonc
{
  "model": { "provider": "vertex", "name": "gemini-3.5-flash" },
  "subagents": [
    {
      "name": "cluster",
      "description": "Read-only cluster investigator. Delegate GKE reads here.",
      "instructions": "@include ./personas/cluster.md",  // inline text or an @include chain
      "model": { "provider": "vertex", "name": "gemini-3.5-flash" },  // omit to inherit the parent's model
      "max_depth": 1,                     // recursion cap; 0 = substrate default
      "tools": ["read_file", "grep"],     // built-in allowlist
      "mcp": ["gke-readonly"],            // MCP servers by name (from mcp.json)
      "skills": ["fleet-audit"],          // skills by name (from skills/)
      "root": "../cluster",               // optional: load own AGENTS.md + skills/ + mcp.json from a content root
      "budgets": {                        // optional: bound one delegation, on both doors
        "max_turns": 20,
        "max_cost_usd": 0.5,
        "max_wallclock_seconds": 300
      },
      "scheduler": "sleep"                // optional: spawn_agent spawns become standing workers (v2.10+)
    }
  ]
}
```

**Fields.** `name` (unique, required) and `description` (required — the parent's model reads it to decide when to delegate). Since v2.9 the pair is injected into the `spawn_agent` schema itself (name + description in the tool description, and `agent` constrained to an enum of the configured names unless ad-hoc spawns are enabled), so a parent can route to a subagent its persona never mentions; write the description as *when to delegate here*, not as a title. `instructions` is the subagent's persona, inline or an `@include` chain expanded through the same scope-confined loader the parent's memory uses; it lands in the user-instruction layer, so the harness contract stays intact beneath it. `model` is its own `ModelConfig` (resolved through the same provider path the parent uses) or omitted to inherit the parent's model — with two exceptions: `anthropic.prompt_cache` and `builtin_tools` carry over from the parent unless the subagent's own block sets them, so neither a project-wide prompt-cache disable nor a project-wide web-search disable can be lost by declaring a model. `builtin_tools` merges per field, since its fields are independent tri-states. `max_depth` caps how deep this subagent may itself nest; independently of it, a subagent may never spawn a subagent it is itself an instance of (self-recursion sits at depth 1, so no cap catches it).

**Tool-surface scoping — the nil / list / empty contract.** `tools`, `mcp`, and `skills` each narrow one dimension of the parent's surface, and each obeys the same three-way rule:

| Field value | Meaning |
|---|---|
| **omitted** (nil) | **Inherit** the parent's full set for that dimension |
| **non-empty list** | **Scope** to exactly the named entries (an unknown name is a fail-loud config error) |
| **empty list** (`[]`) | **Grant none** of that dimension |

So `"mcp": ["gke-readonly"]` gives the subagent only that one server's toolset (not the parent's `gke`), `"mcp": []` gives it no MCP at all, and omitting `mcp` lets it see every server the parent has. Scoping never re-runs `mcp.Build` or re-walks `skills/` — a scoped subagent reuses the parent's already-started MCP toolsets and a name-filtered view of the parent's loaded skills, and every inherited tool still carries the parent's permission gate, so a subagent cannot escalate past what the operator granted the parent.

**One carve-out: delegation is opt-in (v2.9+).** Inheriting `tools` grants the parent's whole built-in registry *except* `spawn_agent` and `stop_agent`. Omitting `tools` says "give me the parent's hardening", not "give me its authority to build a fleet", so a subagent that never asked to delegate doesn't get a delegation surface it can reach for mid-run. To write a deliberate orchestrator subagent, name them: `"tools": ["read_file", "spawn_agent"]`. Whenever the carve-out fires, the subagent's startup line says so — `subagent "cluster": model=…, tools=inherit, spawn=withheld (spawn_agent+stop_agent; list them in tools: to grant)`.

**Independent content root — the `root` field.** Inline `tools`/`mcp`/`skills` can only *narrow* the parent's surface; they cannot give a subagent a persona, skill, or server the parent doesn't also load. When a delegate needs its **own** content — for least privilege (a skill the fleet parent must never reason with) or clean separation (sibling recipe trees under one image) — set `root` to a directory the subagent loads as its **own** scope:

- **Instructions** auto-assemble from `<root>/AGENTS.md` (plus `<root>/AGENTS.d/`), with `@include` confined to the root. An inline `instructions` field still overrides.
- **Skills** load from `<root>/skills/` via a dedicated walk — the subagent's own bundle, independent of the parent's.
- **MCP servers** start from `<root>/mcp.json`, private to the subagent.

With `root` set, the nil / list / empty contract for `mcp`/`skills` still applies but filters **within the root** (omit = all of the root's; a list scopes; `[]` grants none); `tools` remains a built-in allowlist resolved against the binary. A relative `root` resolves against the same base as [`content_roots`](#content_roots-v29) (the agents dir when the config was discovered under one, else the cwd); an absolute path passes through. `root` is operator-declared trust — it is **not** confined to the project root (the sibling-tree case needs `../cluster`) — but a missing or non-directory path is a **loud startup error**, and the subagent stays bound by the parent's permission gate: an independent *content* surface is never a *privilege* escalation.

**Bounding one delegation — the `budgets` block (v2.9+).** A declared subagent is reachable two ways: as a tool the parent calls, and as `spawn_agent { agent: "cluster" }`. `budgets` caps one delegation along three independent dimensions and is honored on **both** doors, because a cap that binds only the door the operator didn't use is worse than no cap — the config reads as though the subagent were bounded.

| Field | Type | Default | Notes |
|---|---|---|---|
| `max_turns` | int | unset | The subagent's **own** model turns, not the parent's. |
| `max_cost_usd` | float | unset | Priced per turn exactly as the session ledger prices it, under the subagent's own model. |
| `max_wallclock_seconds` | int | unset | Measured from the start of the delegation. |
| `final_report` | bool | `false` | When `true`, hitting a budget cap grants one tool-withdrawn final synthesis call (keeping only `return_result` / `finish_task` callable) on both sync and async doors; inherits `agent.final_report` when `false` ([#1304](https://github.com/go-steer/core-agent/issues/1304)). |
| `soft_budget_threshold` | float | `0` | Optional fraction in `(0, 1)` (for example `0.80`) enabling a one-shot wrap-up notice on async/autonomous runs once spend reaches that fraction of `max_cost_usd` or within the final 2 turns of `max_turns`; inherits `agent.soft_budget_threshold` when `0` ([#1304](https://github.com/go-steer/core-agent/issues/1304)). |

Each dimension is independent, and `0` (or an omitted field) means **no declared cap**: the asynchronous door then falls back to the manager's defaults (50 turns / $1 / 10m), and the synchronous door stays unbounded, which is what it has always been. Negative values are a config error rather than being clamped — `0` already means "no cap", so clamping a typo would leave the subagent uncapped while the config said otherwise. A per-spawn `spawn_agent` override may only **tighten** what is declared here.

**A cap that fires does not fail the delegation.** Whatever the subagent produced is returned to the parent, labelled as a partial and naming the cap that stopped it, with a line telling the parent what to do next — re-delegate the remainder with specifics, or finish it itself. Discarding the partial would make the parent pay twice for work it already bought, and the parent is the one holding the goal.

Budgets are the per-delegate complement to the session-wide ceilings: `--max-turn-cost-usd` and `--max-session-cost-usd` bound the whole tree (delegated turns count toward them since v2.9), while `budgets` stops one wandering delegate before it eats that allowance.

**Standing workers — the `scheduler` field (v2.10+).** By default a spawned subagent is a bounded delegation: it finishes as soon as it stops calling tools. Set `scheduler` to make a `spawn_agent { agent: "…" }` spawn a standing worker instead. It gets `schedule_next_turn`, and loops until a budget fires or it returns a result.

| Value | Between turns |
|---|---|
| `"sleep"` | Sleeps in-process until the wake it asked for. It appears on `GET /agents` with `next_wake_at` and `wake_detail`, and on the TUIs' running-tasks bar as a countdown. |
| `"none"` | No scheduler: a bounded delegation, the same as omitting the field. |
| `"default"` / omitted | The manager's default; the `core-agent` binary sets none. |

This is the operator-vetted way to run a standing worker on a daemon started with `--no-repl`. Ad-hoc spawns are off there, so the model can't pick a scheduler itself. Any other value is a startup error, including `"exit_on_defer"`: an ad-hoc spawn may still ask for it, but nothing in `core-agent` restarts a deferred background subagent, so a declared one would end after its first cycle. The field applies only to `spawn_agent`: calling the subagent as a parent tool runs a single delegation, which has no turns to schedule between. The startup line shows the setting: `subagent "cluster-watch": …, scheduler=sleep`.

**Raise `budgets` for a worker meant to keep running.** Without a `budgets` block, a spawn gets the async defaults (50 turns / $1 / 10 minutes), and the wall-clock counts time spent asleep. A watcher that wakes every few minutes is therefore stopped after ten minutes with stop reason `budget`. Set `max_wallclock_seconds`, `max_turns` and `max_cost_usd` to the lifetime you want; there is no unlimited setting, because `0` means "use the default".

**Tell the parent it's a standing worker.** The parent's model sees only `name` and `description`. A standing worker never finishes, so if the parent calls `spawn_agent { …, wait: true }`, its turn blocks until the sync-wait cap. It may also spawn a second watcher when one is already running. Say it in `description`, for example: *"Standing watcher: spawn once, don't wait, stop it with stop_agent."*

**Execution modes, structured output, tiers, capabilities, and Markdown authoring (v3.1+, [#1401](https://github.com/go-steer/core-agent/issues/1401)).** A declarative subagent can also declare a bounded specialist mode, a JSON/YAML output schema, a provider-independent capability tier, a read/write capability assertion, per-server MCP tool allowlists, or be authored as `.agents/subagents/<name>.md`:

| Field | Type | Default | Notes |
|---|---|---|---|
| `mode` | string | `"chat"` (required in `.md`) | `"chat"` (multi-turn conversational delegation, default in `config.json`), `"task"` (bounded tool loop terminated by `finish_task` with stall synthesis), or `"single_turn"` (one toolless model call). In `.agents/subagents/<name>.md`, `mode` is required. Cannot be combined with `scheduler: "sleep"` when `mode` is `"task"` or `"single_turn"`. |
| `output_schema` | string | `""` | Relative path (confined to the enclosing `.agents/` scope root, `.json` / `.yaml` / `.yml`) or inline JSON object schema constraining the subagent's final output. Requires `mode: "task"` or `"single_turn"`. In `task` mode `finish_task`'s parameter schema carries the declared schema and rejects non-conforming calls so the model can self-correct; in `single_turn` mode the call sets `GenerateContentConfig.ResponseSchema` and validates the reply. The parent tool return carries both `result` (string) and parsed `output` (`map[string]any`). |
| `tier` | string | `""` | Capability tier (`"small"`, `"mid"`, `"frontier"`), resolved against the parent's provider (or provider profile's `tiers` map) at startup via `Config.ResolveTierModel`. Mutually exclusive with `model`. |
| `capability` | string | `""` | Optional startup capability check: `"read_only"` refuses to boot if any resolved built-in or MCP tool is mutating (`!tools.IsReadOnlyTool`); `"change_executor"` declares intentional write capability. Omitted means no check runs. |
| `mcp_tools` | object[] | `[]` | Per-server MCP tool allowlist: `[{ "server": "gke", "tools": ["get_pod", "describe_pod"] }]`. Each entry narrows that server's toolset to the listed upstream or namespaced tool names (`mcp.FilterToolset`). When `mcp` is omitted and `mcp_tools` is non-empty, only the servers named in `mcp_tools` are attached. |
| `inherit` | string[] | `[]` | Parent-turn context items automatically appended verbatim to every delegated `request` or `goal` without the parent model re-typing them ([#1499](https://github.com/go-steer/core-agent/issues/1499)). Supported value: `"input"` (the parent turn's triggering user or inbox message). Can also be requested per call via `attach: ["input"]` (or `include_input: true`) on synchronous subagent tools and `spawn_agent`. |

**Markdown subagent files (`.agents/subagents/<name>.md`).** Instead of inlining every specialist in `config.json`, you can place `<agentsDir>/subagents/<name>.md` files with YAML frontmatter (decoded strictly with `KnownFields(true)`) and a Markdown body that becomes `instructions` verbatim:

```markdown
---
description: Diagnoses pod failures in a single GKE cluster.
mode: task
tier: small
capability: read_only
output_schema: ../schemas/finding.json
budgets:
  max_turns: 6
  max_wallclock_seconds: 90
mcp_tools:
  - server: gke
    tools:
      - get_pod
      - describe_pod
---

You are the pod diagnoser. Inspect the target pod and call `finish_task` with your structured finding.
```

`config.Load` discovers `.agents/subagents/*.md` in sorted filename order and appends them to `Config.Subagents` (duplicate names between `config.json` and `.agents/subagents/*.md` fail validation), while `config.Save` excludes Markdown-sourced entries so interactive `/allow` or `/model` writes never copy `.md` subagents into `config.json`. Stale ADK optional state/artifact placeholders (`{key?}`, `{artifact.foo?}`) in the Markdown body are rejected at load time with file and line numbers.

**Remote A2A v0.3 delegates — the `remote` block (v3.1+, [#1396](https://github.com/go-steer/core-agent/issues/1396)).** A declarative subagent can also point at an out-of-process Agent-to-Agent (A2A) v0.3 service instead of running an in-process model. Set `remote` on the `subagents[]` entry:

```jsonc
{
  "subagents": [
    {
      "name": "remote-reviewer",
      "description": "Remote A2A code review service. Delegate PR reviews here.",
      "remote": {
        "a2a": "https://reviewer.example.com/.well-known/agent-card.json",
        "skill": "code-review",
        "skills": ["code-review", "security-scan"],
        "auth": { "type": "bearer", "token_env": "REVIEWER_A2A_TOKEN" },
        "timeout_seconds": 120
      },
      "budgets": {
        "max_wallclock_seconds": 180
      }
    }
  ]
}
```

| Field | Type | Default | Notes |
|---|---|---|---|
| `a2a` | string | `""` | Base URL or full `/.well-known/agent-card.json` URL for agent card discovery. Either `a2a` or `endpoint` is required. |
| `endpoint` | string | `""` | Explicit JSON-RPC 2.0 endpoint override. When set without `a2a`, skips agent card discovery. |
| `skill` | string | `""` | Optional skill ID stamped as `metadata.skill_id` on `message/send` and `message/stream` requests and verified against the agent card. |
| `skills` | string[] | `[]` | Optional allowlist of remote skill IDs; `skill` (if set) must belong to this list and every entry is verified against the remote card. |
| `auth.type` | string | `""` | Only `"bearer"` is supported. |
| `auth.token_env` | string | `""` | Environment variable holding the Bearer token (included in `Config.EnvRefs()`). |
| `timeout_seconds` | int | `120` | Per-invocation timeout in seconds (`0` uses the 120s default, `background.DefaultA2ATimeout`). |
| `allow_card_host_change` | bool | `false` | Permit the JSON-RPC endpoint named by the agent card to be on a different host (or port) than the card itself. Off by default because the Bearer token goes to whichever endpoint is chosen: a card that points elsewhere is refused with `ErrRemoteEndpointUntrusted` rather than trusted. An `https` card naming an `http` endpoint is refused regardless of this setting. |

**What the client will not do with your token.** The configured `a2a` host is the trust anchor. The client fetches the card there, and only follows the card to an endpoint on that same host (unless `allow_card_host_change`), never from `https` down to `http`. When `endpoint` is set it is used as given — the operator typed it — and the card is still fetched from `a2a` (with the token) for skill verification, so the token reaches both configured hosts and no others. It does not follow HTTP redirects at all — on the card fetch or on any JSON-RPC call — because Go keeps `Authorization` across same-host and subdomain redirects, and a 301/302 would also turn the POST into a GET; a redirect surfaces as `returned HTTP 3xx`. Library embedders who substitute their own client via `background.WithA2AHTTPClient` take that responsibility on themselves.

When the parent calls `spawn_agent { agent: "remote-reviewer", goal: "…" }` (either async or with `wait: true`), the background manager routes the spawn through `background.A2AClient` (the shipped `RemoteAgentSpawner`): if the remote agent card advertises `capabilities.streaming: true`, the client uses `message/stream` over Server-Sent Events and feeds `status-update` and `artifact-update` frames into the parent's background alert inbox and `Handle.LastReport()`; otherwise it falls back to `message/send` + `tasks/get` polling. Calling `stop_agent` or exceeding `budgets.max_wallclock_seconds` sends `tasks/cancel` to the remote server. Because a remote A2A subagent runs out of process with its own model, persona, and tools, `remote` cannot be combined with in-process fields (`root`, `instructions`, `model`, `tools`, `mcp`, `skills`, `scheduler`, `max_depth`). Likewise, because the A2A v0.3 wire protocol does not report token usage or model turn counts back to the caller, remote delegations do not accrue toward local `budgets.max_turns`, `budgets.max_cost_usd`, or the parent session's `max_turn_cost_usd` / `max_session_cost_usd` spend ledger — only `budgets.max_wallclock_seconds` and `remote.timeout_seconds` bound a remote delegation locally.

### REPL keybindings (v1.3.0+)

The bundled CLI's REPL recognizes Claude Code-style mid-turn interrupts:

| Key | Effect |
|---|---|
| **ESC** | Cancel the current turn. Conversation context is preserved; you can type a redirect. |
| **Ctrl+C** (single) | Same as ESC. Prints a hint that pressing again exits. |
| **Ctrl+C** twice within 1 s | Exit the REPL cleanly. |
| **Ctrl+D** | EOF — exit the REPL. |

Auto-enabled when stdin is a TTY. Disabled silently for piped / non-TTY use (Ctrl+C falls back to the legacy process-level exit). The REPL's startup banner reflects which mode is active. See [Library API → REPL keybindings](/embed/api/#repl-keybindings-v130) for the underlying mechanism.

### Library callers

The `permissions.Prompter` interface is public:

```go
type Prompter interface {
    AskApproval(ctx context.Context, req PromptRequest) (Decision, error)
}
```

`permissions.StdinPrompter(in, out)` is the implementation the CLI uses; wire your own if you have a different UI (a TUI, a web prompt, a chat-based approver, etc.). Pass it via `permissions.FromConfig(cfg, projectRoot, userRoot, prompter)` when constructing the gate.

---

## `path_scope`

Extra paths file tools may touch outside the default project root + user home.

| Field | Type | Default | Notes |
|---|---|---|---|
| `allow` | string[] | `[]` | Patterns. Exact paths, directory trees ending in `/...`, or `path/filepath.Match` globs. Grants both read + write. |
| `allow_paths` | object[] | `[]` | Typed form: each entry is `{ "path": "<pattern>", "mode": "r"\|"w"\|"rw" }` (long forms `read` / `write` / `readwrite` also accepted). Composes with `allow`. Also available as the repeatable `--allow-path PATH:MODE` CLI flag for one-off grants. |

Example:

```json
{
  "path_scope": {
    "allow": [
      "/etc/myapp/...",
      "/var/log/myapp.log",
      "~/scratch/*.json"
    ]
  }
}
```

---

## `agent`

Runtime tuning for the agent loop.

| Field | Type | Default | Notes |
|---|---|---|---|
| `max_steps` | int | `50` | Max tool-call cycles within a single turn before the agent gives up (0 = unbounded). When `final_report` is `true`, reaching `max_steps` grants one additional model call with a synthesis nudge and tools withdrawn (declarations kept, function calling set to none, [#1623](https://github.com/go-steer/core-agent/issues/1623)) so the turn ends with a final report from the evidence already gathered ([#1500](https://github.com/go-steer/core-agent/issues/1500)). |
| `final_report` | bool | `false` | When `true`, hitting `max_steps`, a sync `task`-mode subagent's budget, or an async/autonomous subagent's `max_turns` / `max_cost_usd` / `max_wallclock_seconds` cap grants one final synthesis call instead of stopping immediately; tool declarations are kept ([#1623](https://github.com/go-steer/core-agent/issues/1623)), investigative tools are withdrawn, and subagents may call only `finish_task` or `return_result` ([#1500](https://github.com/go-steer/core-agent/issues/1500), [#1304](https://github.com/go-steer/core-agent/issues/1304)). |
| `soft_budget_threshold` | float | `0` | Optional fraction in `(0, 1)` (for example `0.80`) that injects a single wrap-up notice on async/autonomous subagents once spend reaches that fraction of `max_cost_usd` or within the final 2 turns of `max_turns`. `0` disables the notice; the 100% hard ceiling remains intact ([#1304](https://github.com/go-steer/core-agent/issues/1304)). |
| `max_turn_cost_usd` | float | `0` | Per-turn spend ceiling in USD (0 = disabled). When a single turn's cumulative cost (across all model calls + subtask costs) meets or exceeds this value, the agent emits a `cost_ceiling` [`guardrail-trip`](/reference/attach-http/#guardrail-trips-protocol-1130) event, records the trip in the session's event log ([#1258](https://github.com/go-steer/core-agent/issues/1258)), and **ends that turn**; the session is not halted and a further turn starts from a fresh per-turn budget — though nothing starts one on its own, so a `-p` one-shot ends there with exit 1 ([#1140](https://github.com/go-steer/core-agent/issues/1140)). Three turns in a row that each trip it do halt the session, and that halt needs an operator reset (`/guardrail reset`, or `POST /sessions/{id}/guardrails/reset`) — see [Cost ceiling](/concepts/context-management/#cost-ceiling-kill-switch--since-v25). CLI: `--max-turn-cost-usd`. |
| `max_session_cost_usd` | float | `0` interactive / `10.00` unattended | Session-level spend ceiling in USD (0 = disabled). Cumulative across every turn including subtasks; same trip + refuse behavior. Recovering from a session trip needs `/guardrail reset +<usd>` (or `additional_budget_usd`) — a bare reset re-trips, since the accumulator is already past the bar. When neither this field nor `--max-session-cost-usd` is set, unattended runs (`-p`, `--no-repl`, or a non-TTY stdin) get a `$10.00` backstop and interactive runs stay disabled. Set this field to `0` — or pass `--max-session-cost-usd=0` — to opt an unattended run back out. CLI: `--max-session-cost-usd` (overrides this field, including an explicit `0`). |
| `max_daily_cost_usd` | float | `0` | Process-wide rolling 24-hour spend ceiling in USD across all sessions (0 = disabled, [#1275](https://github.com/go-steer/core-agent/issues/1275)). Queries `agent_budget_spend` (`SpendStore.FoldSince`) when `--session-db` / attach mode is on so spend persists across restarts and evictions, and falls back to an in-memory rolling 24h ledger otherwise. Checked before each turn, before each model request (input estimate), in-turn, and at turn boundaries; transient spend-store errors fail closed without permanently latching a halt. Pre-request reservations are per-session rather than cross-session, so concurrent sessions can admit in-flight calls against the same remaining headroom before settlement. Tripping halts the tripping session and refuses turns on sibling sessions until spend ages out of the 24h window or an operator runs `/guardrail reset +<usd>` (or `POST /sessions/{id}/guardrails/reset` with `additional_budget_usd`). CLI: `--max-daily-cost-usd` (overrides this field, including an explicit `0`). |
| `session_title` | bool | `true` | Give each session a short label derived from its first prompt, so a session picker (`/switch`, [`core-agent-tui`'s startup picker](/reference/core-agent-tui/), `GET /sessions`) lists work instead of IDs. Costs one cheap-tier call per session — the small-tier model `--agentic-small-model` resolves to. Providers with no cheap tier don't get an extra call at all: the title falls back to the head of the operator's own prompt. Set `false` to turn inference off; a session can still be named by hand. |
| `display_name` | string | `""` | Operator-visible per-deployment label. Rendered in the TUI status-line banner (`core-agent · <name> · ◇ model`) so operators can distinguish between multiple agent deployments across windows. Empty falls back to the bare wordmark. |
| `description` | string | `""` | Human-readable summary of what this agent does. Surfaced by `/.well-known/agent-card.json` when the agent-card endpoint is enabled (see [Agent card](/reference/agent-card/)). Required (via file or `--agent-card-description` flag) to enable that endpoint. |
| `append_system_prompt` | string | `""` | Operator text appended to the assembled system prompt as its final layer (v2.8, #459). The built-in harness contract, provider quirks, and mode overlay stay intact underneath — this is the encouraged customization path. CLI: `--append-system-prompt <text\|@file>` (flag beats config). |
| `system_prompt_file` | string | `""` | Path to a file whose contents **replace** the assembled system prompt wholesale. You lose the harness contract (compaction summaries arrive unexplained; tool-dispatch rules are gone) — tool-use degradation is on you; prefer `append_system_prompt`. CLI: `--system-prompt-file` (flag beats config). |

### `agent.auto_continue`

Automatic continuation of interrupted turns ([design](https://github.com/go-steer/core-agent/blob/main/docs/auto-continue-design.md), #539/#558/#559). When a daemon-hosted agent finds a fresh interrupted turn in its committed history — an unanswered user message, a dangling tool call, or a repaired-but-unconsumed tool result — it queues a synthesized system-note turn ("the previous turn did not complete… continue") instead of waiting for the next human message. The note describes only what was detected, not a cause: interruption is inferred from tail shape and the retry loop below fires it with no restart, so it never claims a "daemon restart" (#615). Continuation turns are queued under the `core-agent/auto-continue` identity (visible in the audit log; if the note happens to drain into one turn with a concurrently-arriving human message, the human becomes the turn originator and the note text still marks the turn), guarded by the session run lock against double-continuation in shared-DB fleets, and spend under the session's normal cost ceilings. Self-healing (v2.8, #575): a continuation that fails transiently is retried in-lifetime up to the per-session cap (3 attempts / hour, minutes apart) rather than waiting for a reboot or a human message — `retry` controls this and is on by default when the feature is enabled. A true crash loop still bottoms out on the crash-loop breaker (3 attempting boots / 10 min → stand down). Deliberately-interrupted turns (`POST /interrupt`) are never resurrected, and a session whose turn is **still generating** is left alone (#796): committed history cannot tell an interrupted turn from a running one — both end in an unanswered user message — so the trigger asks the agent whether a turn is in flight before it acts, which is what stops a retry tick that lands inside a long generation from drawing a second, duplicate reply.

**On by default when it can apply (#559):** a multi-session daemon or a headless `--no-repl` daemon, both with `--session-db` (there is nothing to detect against without a durable eventlog). It stays off — silently — for interactive REPL/TUI runs and in-process library use, so those callers are never surprised by unattended token spend; set `enabled: false` to opt out anywhere. When it turns on by default (rather than by an explicit `enabled: true`) the daemon logs a one-line notice naming the opt-out knob. Three triggers share the machinery: lazy resume on first touch (multi-session), a bounded boot-time scan over persisted sessions (multi-session), and the startup session of a headless `--no-repl` daemon (#558 — the `examples/gke-deploy` shape, checked once at boot). Autonomous runs are unaffected — they have their own checkpoint/resume machinery.

| Field | Type | Default | Notes |
|---|---|---|---|
| `enabled` | bool (tristate) | *unset* | Tristate. Omit for the precondition-gated default (on for a multi-session or `--no-repl` daemon with `--session-db`, off elsewhere). `true` forces it on where it can apply (and warns-and-ignores where it cannot); `false` is a hard opt-out that survives the default flip. |
| `freshness` | duration | `"1h"` | Only interruptions younger than this are continued; staler ones wait for the next real message. Explicit `"0s"` disables the window (always continue). |
| `max_per_boot` | int | `10` | Caps how many sessions the boot-time scan continues in one daemon start, oldest interruption first; the rest are logged and resume on touch. The lazy-resume trigger ignores it. |
| `retry` | bool | `true` | In-lifetime self-heal (#575): re-runs the guarded pass on `retry_interval` so a transiently-failed continuation recovers without a reboot. Still bounded by the per-session cap and the crash-loop breaker. Set `false` for the old one-shot-per-boot behaviour. |
| `retry_interval` | duration | `"5m"` | How often the retry driver re-checks. Must be `> 0`. The per-session single-retry window (10 min) is the effective cadence regardless, so shorter intervals mostly just re-check sooner after a lock frees. |

Opt out (the only line most daemons need, now that it defaults on):

```json
{ "agent": { "auto_continue": { "enabled": false } } }
```

Or tune the on-by-default behaviour — every field is optional:

```json
{ "agent": { "auto_continue": { "freshness": "1h", "max_per_boot": 10, "retry": true, "retry_interval": "5m" } } }
```

### System prompt layers (v2.8)

Since #459 the system prompt is assembled from ordered layers, stable → volatile:

| # | Layer | Source | Changes when |
|---|-------|--------|--------------|
| 1 | Core contract | `agent.CoreInstruction` (compaction/handover framing, tool-dispatch rules) | core-agent release |
| 2 | Provider quirks | selected from the model identifier and enabled tool surface (Gemini: tool-gated parallelism mandate, omitted when tool-less; Claude: none) | model or enabled tools change |
| 3 | Mode overlay | interactive (default) or autonomous via `agent.WithMode` | mode changes |
| 4 | User memory | the instruction loader (AGENTS.md and friends, user → project → per-caller) | project/session |
| 5 | Operator append | `append_system_prompt` / `--append-system-prompt` / `agent.WithExtraInstruction` | deployment |

Later layers win on conflict — your AGENTS.md overrides the built-in communication defaults, but nothing short of `system_prompt_file` overrides the core contract. The `/memory` slash (and attach endpoint) reports the active layer stack as its first row.

---

## `session`

Session-scoped defaults picked up on startup.

| Field | Type | Default | Notes |
|---|---|---|---|
| `task_class` | string | `""` | Operator-declared task class — picks a bundle of defaults (model tier, compaction threshold, agentic-tools posture, ask mode, built-in tool set, plan-first posture) tuned for the kind of work being done. One of `debug`, `implement`, `chat`, `research`, `review`. Empty = no task class (substrate defaults). Explicit config fields + CLI flags always win over the task-class profile. CLI: `--task`. See [Context management → Task class](/concepts/context-management/#task-class). |

---

## `state` (v3.2+)

Where a session's durable state lives. Only the transcript has a backend other than the local SQLite file so far; see [Sessions → Agent Engine Sessions as the transcript](/concepts/sessions/#agent-engine-sessions-as-the-transcript-v32).

| Field | Type | Default | Notes |
|---|---|---|---|
| `transcript.backend` | string | `"sql"` | `"sql"`: the `--session-db` file holds the transcript. `"agentengine"`: Vertex AI Agent Engine Sessions holds it; the local file is still required for control and state, so this implies `--session-db` (and conflicts with `--session-db=false`). |
| `transcript.agentengine.reasoning_engine` | string | top-level `agent_engine` | Full resource name `projects/P/locations/L/reasoningEngines/N`; the regional API endpoint is derived from `L`. When empty, the top-level `agent_engine` block (shared with `memory`) is used; one of the two is required for `agentengine`. Auth is Application Default Credentials. |
| `transcript.agentengine.session_ttl` | duration | `"720h"` | Expiry set on every session and refreshed on append once half has elapsed. Service minimum `"24h"`. |

---

## `safety`

Startup safety checks that guard against footguns.

| Field | Type | Default | Notes |
|---|---|---|---|
| `small_tier_parent` | string | `"warn"` | What to do when an interactive session resolves to a small-tier parent model (Flash / Haiku-class — these work well as `agentic_*` subtask workers but loop and stall as the parent). One of `warn` / `refuse` / `allow`. `warn` logs a one-line operator notice and proceeds; `refuse` exits with a config error; `allow` suppresses the check. Skipped under `-p`, `--yolo`, or when the model's tier can't be classified. CLI: `--small-tier-parent`. |
| `watchdog` | string | mode-dependent | Behavioral-watchdog posture, as a ladder: `off` (no observation), `warn` (observe + alert the operator), `feedback` (warn + inject the observation into the model's next turn as a `[watchdog]` block), `enforce` (feedback + stop the agent: a session-scoped Critical halts until `/guardrail reset`, a turn-scoped one — `no-op-streak`, `plan-churn`, or opt-in `spend-without-progress` — ends only that turn and auto-continue stands down on it, and three turns in a row ended that way escalate to a session halt, [#1090](https://github.com/go-steer/core-agent/issues/1090), [#1300](https://github.com/go-steer/core-agent/issues/1300), [#713](https://github.com/go-steer/core-agent/issues/713)). Unset resolves to **`enforce` for unattended runs** (`-p`, `--no-repl`, or a non-TTY stdin) and **`warn` for interactive REPL/TUI runs**. Set it here so a recipe ships its own backstop instead of relying on every invocation passing the flag. CLI: `--watchdog` (overrides this field). See [Context management → Watchdog](/concepts/context-management/#watchdog-behavioral-observer--since-v25). |
| `progress_guard` | object | `{ "warn_cost_usd": 0.50, "max_cost_usd": 0, "min_turns": 8 }` | Configures the watchdog's [`spend-without-progress`](/concepts/context-management/#spend-without-progress-v33) signal ([#713](https://github.com/go-steer/core-agent/issues/713)). Fields: `warn_cost_usd` (USD spent without substantive progress before a `Warn` alert; `0` disables the warn stage), `max_cost_usd` (optional USD spent without progress before a turn-scoped `Critical` cut under `watchdog: "enforce"`; `0` disables turn cuts; must be strictly greater than `warn_cost_usd` when both are positive), and `min_turns` (minimum billed model turns since the last progress boundary before either threshold evaluates; `0` checks on any turn). |
| `parallel_subagent_writes` | string | `"refuse"` | Whether two **background** subagents that can both write may run at once — every in-process agent shares one working directory unless `"worktree"` is set, and unlike two tool calls inside one agent they are not covered by the mutation serializer. `refuse` rejects the second spawn with an error naming the agent holding the tree; `worktree` provisions a dedicated detached `git worktree` per write-capable background subagent and isolates its `cwd` and file writes to that worktree so concurrent writers do not collide; `warn` starts it on the shared tree and logs an operator notice; `allow` disables the check. Classification is on the *granted tools*, not on an observed collision, so a subagent holding `bash` counts as a writer even if it only runs tests; read-only spawns are never refused, and neither is a writer spawned after the first has terminated. For out-of-process parallel writes use `spawn_remote_agent`. See [Subagents → They all share one working directory](/agent-design/subagents-and-wrappers/#they-all-share-one-working-directory-v210). |
| `bash_search_gate` | string | `"enforce"` | What happens when the model reaches for a search-shaped shell command — `grep`/`egrep`/`fgrep`/`rg`/`ag`/`ack` or `find`/`fd` — while the native `grep` / `glob` tools are registered. `enforce` refuses the call with an error naming the native tool; `warn` runs it and attaches a `notice` to the result; `allow` disables the check. Piped searches (`go test ./... \| grep -v ok`) and `find` with an action predicate (`-delete`, `-exec`) are never gated — the native tools can't do those. Nor is a binary whose replacement this build didn't register: put `grep` in `tools.disable` and `bash grep` stops being refused, since the refusal would name a tool the model can't call. CLI: `--bash-search-gate`. See [Tools → The bash search gate](/concepts/tools/#the-bash-search-gate). |
| `sandbox` | object | `{ "mode": "auto" }` | Execution sandboxing and workspace write containment ([#651](https://github.com/go-steer/core-agent/issues/651)). Fields: `mode` (`"auto"` default — enforces workspace write boundaries in `yolo` and `acceptEdits`, blocks protected host credential/startup paths, and wraps `bash` when a usable OS/container driver is detected, falling back cleanly to best-effort `policy` otherwise; `"enforce"` — requires a working OS/container driver and fails closed if `scope_children` is enabled without Landlock ABI 2+; `"off"` — disables sandbox checks and logs a warning), `driver` (`"auto"` default, `"policy"` best-effort defense-in-depth only — not a security boundary, `"bwrap"`, `"seatbelt"`, or `"container"`), `network` (`"allow"` default or `"none"` to isolate network in `bwrap`/`seatbelt`/`container` and block outbound network CLI binaries), `writable_paths` (`string[]` of extra host paths writable inside the sandbox), `container_image` (image required when `driver: "container"`), `container_runtime` (`"docker"` or `"podman"`, auto-detected when omitted), and `scope_children` (`false` default; `true` starts each `bash` command in a Landlock domain of its own, so the command and its children can't ptrace-attach to the agent, read its `/proc/<pid>` `mem` or `environ`, follow its `fd` links, or, on Landlock ABI 6+, signal it; sockets (the agent's attach socket included), other processes that act for the command (such as `systemd-run --user` or the agent's own `git` running a repository hook) and privileged daemons aren't restricted; on Landlock ABI 2 to 5 commands can't mount, so config validation rejects combining it with `bwrap`, `container`, or `enforce`+`auto` (and in `mode: "auto"` + `driver: "auto"` the runtime skips `bwrap` and falls back cleanly to `policy`); honoured from this config or the permission gate's sandbox, and `mode: "off"` in either turns it off; an agent binary with file capabilities or setuid can't use it (every scoped command exits 126); without Landlock ABI 2, Linux 5.19+, `mode: "auto"` warns once and runs commands unscoped while `mode: "enforce"` fails closed). CLI: `--sandbox [mode\|driver]` and `--no-sandbox`. See [Permissions → Execution sandboxing](/concepts/permissions/#execution-sandboxing---sandbox-safetysandbox). |

---

## `compaction`

Overrides for the automatic context-window compaction trigger. See [Context management → Compaction](/concepts/context-management/) for the full picture.

| Field | Type | Default | Notes |
|---|---|---|---|
| `threshold` | float | tier default | Fraction of the model's context window (0-1) at which compaction fires, for every tier. Your own `threshold_by_tier` entries still win for their tier; the built-in tier defaults do not. When unset, the tier defaults apply. |
| `threshold_by_tier` | object | see notes | Per-model-tier defaults keyed by tier name (`frontier`, `mid`, `small`, ...). Lets a shared config target different thresholds per model without a per-project override. |

---

## `checkpoint` (v2.9+)

Which parties may declare a task boundary. Distinct from `compaction`: compaction fires on context-window utilization with no model involvement, so turning checkpointing off does **not** turn off context reduction. See [Context management → Choosing who declares a boundary](/concepts/context-management/).

| Field | Type | Default | Notes |
|---|---|---|---|
| `mode` | string | `"model"` | `model` registers the model-facing `mark_task_done` tool alongside the operator's `/done` and the post-turn heuristic. `operator` keeps `/done` and the heuristic but withholds `mark_task_done`, so the model cannot self-declare completion — the posture for a long-lived service, where `mark_task_done`'s completion-report framing produced sixteen calls in one session and answers that restated closed work. `off` disables checkpointing entirely; `/done` then reports no checkpointer. CLI: `--checkpoint` (overrides this field). The older `--no-checkpoint` is a deprecated alias for `off`. |

Set it here rather than on the command line so a recipe ships its posture with its content, instead of relying on every invocation and deploy manifest remembering a flag — same argument as `safety.watchdog`.

```json
{ "checkpoint": { "mode": "operator" } }
```

---

## `ui`

Presentation choices for the in-process TUI (`core-agent`). `/theme`, `/mouse` and `/permissions layout` write back here when used, so a choice made at the keyboard survives the next launch; any field can equally be set by hand.

These fields are read by `core-agent` only. The remote attach client (`core-agent-tui`) reads no config file; its equivalent of `mouse: false` is the [`--no-mouse` flag](/reference/core-agent-tui/#flags). It always starts with the overlay permission prompt, and `/permissions layout` there lasts the session.

| Field | Type | Default | Notes |
|---|---|---|---|
| `theme` | string | `"auto"` | One of the reserved buckets `auto` / `dark` / `light`, or any named theme from core-tui's BuiltinThemes registry (e.g. `gopher`, `google`). `auto` (or empty) lets core-tui detect the terminal background via OSC-11; explicit `dark` / `light` skips that query. Validation accepts any lowercase `[a-z0-9_-]{1,64}`; unknown names fall back to the auto path at launch. |
| `mouse` | bool | `true` | Terminal mouse capture so the wheel scrolls the chat viewport. When enabled, plain click-drag no longer selects text: the terminal never sees the drag. The bypass modifier is terminal-specific — Shift-drag on most terminals; in VS Code's integrated terminal (xterm.js), Shift-drag, or Option-drag on macOS, which needs `terminal.integrated.macOptionClickForcesSelection` on (off by default, and a workspace `.vscode/settings.json` overrides your user or remote value); and some terminals let you rebind or disable it entirely. Set this to `false` when you would rather keep native selection than wheel-scroll. `/mouse` toggles capture at runtime and writes the new state back here, always as an explicit `true` or `false` — an absent field means "no opinion", and the default is on, so a toggle-off that cleared the field would persist the opposite of what you asked for. |
| `permission_layout` | string | `"overlay"` | How the TUI draws a permission prompt. `overlay` (or empty) is a centered modal that dims the chat until you decide; `inline` draws the prompt as a block in the chat flow, directly under the tool call that asked, so the surrounding context stays visible. Any other value fails config validation. `/permissions layout` toggles between the two at runtime and `/permissions layout inline` / `/permissions layout overlay` set one; either writes the choice back here as an explicit value. A prompt already open keeps its layout — the switch applies from the next one. |

---

## `tool_output`

Caps tool result size before it enters model context. Prevents a runaway `cat /huge.log` from blowing through your token budget. The built-in tools (`read_file`, `read_many_files`, `write_file`, `edit_file`, `list_dir`, `glob`, `grep`, `bash`, `todo`) honor these caps; consumer-provided tools should call `tools.Truncate(...)` to do the same.

| Field | Type | Default | Notes |
|---|---|---|---|
| `max_bytes` | int | `32768` | Per-tool-result byte cap. |
| `max_lines` | int | `500` | Per-tool-result line cap. |
| `per_tool` | object | see below | Per-tool overrides keyed by tool name. |

Default `per_tool` overrides (apply to the built-in tools that ship with core-agent):

```json
{
  "tool_output": {
    "per_tool": {
      "bash":      { "max_bytes": 65536,  "max_lines": 2000 },
      "read_file":       { "max_bytes": 262144, "max_lines": 5000 },
      "read_many_files": { "max_bytes": 262144, "max_lines": 5000 },
      "view_file_outline": { "max_bytes": 65536, "max_lines": 2000 },
      "glob":            { "max_bytes": 32768,  "max_lines": 500 },
      "grep":            { "max_bytes": 262144, "max_lines": 5000 }
    }
  }
}
```

(`list_dir` falls back to its compile-time default of 32 KB / 500 lines when no override is set; the same for any other unlisted tool.)

core-agent ships these tools by default in the bundled CLI; library callers opt in with `tools.Build(cfg, gate, tools.Default())`. Override per-tool caps with the per-tool block above; add an entry under `per_tool` for any consumer-provided tool that should follow a non-default cap.

---

## `tools`

Controls which built-in tools are wired into the bundled CLI. Defaults to the full set; list entries here to turn specific tools off without disabling the whole suite.

| Field | Type | Default | Notes |
|---|---|---|---|
| `disable` | string[] | `[]` | Built-in tool names to turn off. Valid: `bash`, `read_file`, `read_many_files`, `view_file_outline`, `write_file`, `edit_file`, `delete_file`, `stat`, `list_dir`, `glob`, `grep`, `json_query`, `fetch_url`, `alert`, `wait_and_verify`, `todo`, `record_plan`, `sciontool_status`. Unknown names cause a startup error. |
| `wait_and_verify` | object | `{}` | Bounds for the [`wait_and_verify`](/concepts/tools/#wait_and_verify-v29--bounded-poll-until-condition) poll loop. See below. |
| `call_peer` | object | `{}` | Off by default. Delegation to peer agents registered with this daemon's peer hub. See below. |
| `spawn_agent` | object | `{}` | Bounds for the `spawn_agent` built-in's blocking form. See below. |

Example — keep everything except shell access:

```json
{
  "tools": {
    "disable": ["bash"]
  }
}
```

The `--disable-tools=bash,write_file` CLI flag composes with this list by union — anything disabled in either path is off. To turn the entire suite off, use `--no-builtin-tools` (which makes `tools.disable` and `--disable-tools` moot).

A [task class](/concepts/context-management/#tools-and-plan-first-since-v29) can drop tools too — `--task=debug|research|review` removes `bash`. That is a *default*, so `--enable-tools=bash` puts it back. `--enable-tools` cancels the class's opinion only: it cannot re-enable something listed here or in `--disable-tools`, and passing both is a startup error rather than a silent win for either side. Naming a tool no class dropped is a no-op; naming a tool that doesn't exist fails at startup.

### `tools.wait_and_verify` (v2.9+)

| Field | Type | Default | Notes |
|---|---|---|---|
| `poll_allow` | string[] | `[]` | Tools that may be polled despite not being classified read-only by the runtime. Use the name the **model** sees, i.e. namespaced for MCP: `<server>_<tool>`, joined by a **single** underscore (`gke_get_pod`, not `gke__get_pod` or `get_pod`). A name that matches nothing is not an error — the poll is simply refused at call time. |
| `max_timeout_seconds` | int | `300` | Ceiling on the tool's `timeout_seconds` argument. A larger request is an error, not a silent clamp. |
| `max_attempts` | int | `60` | Ceiling on the tool's `max_attempts` argument. |

`wait_and_verify` refuses to poll anything the runtime can't classify as read-only, so it can never turn one approved call into sixty mutations. An MCP tool is classified from its server's `readOnlyHint` annotation where the server publishes one; a server that publishes nothing leaves every tool on the fail-safe *mutating* side, and `poll_allow` is the operator's explicit, per-tool assertion that a given tool only observes state:

```json
{
  "tools": {
    "wait_and_verify": {
      "poll_allow": ["gke_get_pod", "gke_list_events"],
      "max_timeout_seconds": 300,
      "max_attempts": 60
    }
  }
}
```

Reach for this last. If the server annotates its tools, it has already answered and nothing needs to go here — all 15 tools on GKE's `/mcp/read-only` and all 23 on its full `/mcp` publish a `readOnlyHint`. If it annotates nothing but is read-only in its entirety, declare that once with [`read_only: true`](/concepts/mcp/#read-only-tools-and-servers) in `mcp.json`. `poll_allow` is what neither reaches: a pollable tool on an unannotated server that also mutates.

Polling adds no authority: each attempt dispatches through the same permission gate, path scope, URL scope, plan-first gating and output caps a direct model call would hit.

### `tools.call_peer` (v2.9+)

Registers a `call_peer` tool that hands a self-contained prompt to another core-agent daemon and returns its answer. Off by default, and it refuses to boot outside a [peer hub](/reference/attach-http/#peer-registry): `enabled: true` without `--attach-listen`/`--attach-unix-socket` **and** `--attach-peer-hub` is a startup error rather than a tool that registers and then fails every call.

| Field | Type | Default | Notes |
|---|---|---|---|
| `enabled` | bool | `false` | Wire the tool in. Requires attach mode plus `--attach-peer-hub`. |
| `name` | string | `call_peer` | Rename the model-facing tool. Must be `[A-Za-z_][A-Za-z0-9_]{0,63}` — it becomes a function name in the model's schema, which rules out hyphens and dots. Renaming moves the permission key with it (see below). |
| `description` | string | *(generated)* | Override the tool description. The default tells the model the roster is dynamic and that calling with an empty peer name returns the current list. |
| `token_env` | string | `""` | Environment variable holding the bearer token for peer daemons. If set and the variable is unset or empty, the call fails rather than going out anonymously. |
| `timeout_seconds` | int | `120` | Per-call deadline, covering session creation through turn end. Ceiling `900`; a larger value is a config error, not a clamp. |
| `max_response_bytes` | int | `16384` | Cap on the peer's answer. Past the cap the tool stops reading and returns `truncated: true`. |

```json
{
  "tools": {
    "call_peer": {
      "enabled": true,
      "token_env": "PEER_TOKEN",
      "timeout_seconds": 120
    }
  }
}
```

Three properties are true by construction rather than by instruction:

- **The model cannot name a destination.** `call_peer` takes `peer` and `prompt` — no URL, no host, no port. The only place a destination comes from is the hub's peer registry, so a prompt-injected "call `http://169.254.169.254/…`" resolves to nothing and the error lists the registered peers. This is the same shape as the [`alert`](/concepts/tools/#alert) tool's named-channel argument.
- **No credential is model-visible.** The bearer token comes from `token_env` in the daemon's environment; it never appears in the tool schema, the arguments, or the transcript.
- **Every call is bounded.** One deadline and one byte cap, both operator-set, both enforced in the tool rather than left to the peer's good behaviour.

Each call opens a **fresh session** on the peer via `POST /sessions`, so two callers can't interleave prompts into one transcript, and the peer's reply is unambiguously the answer to this request. That makes `attach.multi_session.enabled` a hard requirement **on the peer** — a peer without it answers `501`, and the tool appends the fix to the error. The delegated turn lives in the peer's own event log under the returned `session_id`, which the result carries so an operator can go read it.

Delegation is gated per peer. The permission key is `call_peer:<peer-name>`, so `--deny call_peer:prod-*` or an allow-list works the way it does for any other tool, and a `name` override moves the key with it (`ask_operator:ops`). Declarative subagents inherit the tool from the parent's already-gated catalog, so one parent-level policy covers the parent and its subagents together.

### `tools.spawn_agent` (v2.9+)

Knobs for the `spawn_agent` built-in itself. The subagents it can reach are declared in the top-level [`subagents`](#declarative-subagents-v29) array; this section only bounds the tool. Disable the tool entirely with `--no-background-agents`.

| Field | Type | Default | Notes |
|---|---|---|---|
| `sync_wait_timeout` | string | `5m` | How long `spawn_agent {wait: true}` holds the parent's turn open, as a duration string. `"0s"` removes the cap. Negative is a config error. |

```json
{
  "tools": {
    "spawn_agent": {
      "sync_wait_timeout": "15m"
    }
  }
}
```

The cap is on the **wait**, not on the subagent. When it fires the tool returns and the subagent keeps running; its result arrives on a later turn as a pushed report. So the setting trades parent latency against whether the parent sees the answer in the turn that asked for it — and a parent handed a timeout tends to redo the work itself rather than wait, which is the expensive outcome. Five minutes fits typical subagent latencies; a deep diagnostic against a remote API, with hundreds of milliseconds per call and large payloads, routinely runs longer.

`"0s"` is honored as *no cap* rather than snapped back to the default: the wait then ends when the subagent finishes on its own turn and wall-clock budgets, or when the parent's context is canceled. That is a reasonable choice for a recipe whose subagents carry tight budgets of their own, and a poor one otherwise — those budgets become the only bound left.

CLI equivalent: `--subagent-sync-wait=15m`, which beats the config field. Both apply to the daemon's own manager and to every per-tenant manager a multi-session daemon stands up, so a tenant session can't drift from the daemon's cap.

---

## `mock`

Configures the `echo` and `scripted` mock providers, plus the orthogonal recording wrapper. See [Providers → Echo](#echo-mock) and [Providers → Scripted](#scripted-mock) for the full story; this section is the schema.

| Field | Type | Default | Notes |
|---|---|---|---|
| `script` | string | `""` | Path to a JSONL transcript. **Required** when `model.provider: scripted`. |
| `strict` | bool | `false` | Scripted: assert each incoming request's `Contents` JSON-equal the recorded request. Catches prompt-construction regressions. |
| `record` | string | `""` | Write a JSONL recording of every LLM turn to this path. Works with **any** provider, not just the mocks. |

Example — record a real Gemini session for later replay:

```json
{
  "model": { "provider": "gemini" },
  "mock":  { "record": "fixtures/last-session.jsonl" }
}
```

Example — replay it under tests:

```json
{
  "model": { "provider": "scripted" },
  "mock":  { "script": "fixtures/last-session.jsonl", "strict": true }
}
```

CLI flags `--script`, `--script-strict`, and `--record-to` override the corresponding fields. `--record-to` is the orthogonal one — it's safe to combine with any provider.

---

## `otel`

OpenTelemetry exporter config. Off by default — a fresh invocation makes zero outbound spans. See the [OpenTelemetry concept page](/concepts/otel/) for enabling, span tree, K8s deployment, and pitfalls.

| Field | Type | Default | Notes |
|---|---|---|---|
| `exporter` | string | `none` | One of `none`, `console`, `otlp`. |
| `endpoint` | string | `""` | OTLP endpoint when `exporter: otlp` (or set via standard `OTEL_EXPORTER_OTLP_ENDPOINT` env). |

Console mode prints span JSON to stderr — useful for local debugging. OTLP mode honors all the standard `OTEL_*` env vars.

### `otel.metrics`

Metrics run on a separate pipeline from traces (the daemon builds its own MeterProvider — ADK-go has none). Off by default. See the [Metrics concept page](/concepts/metrics/) for the instrument inventory, PromQL samples, and caveats.

| Field | Type | Default | Notes |
|---|---|---|---|
| `exporter` | string | `none` | One of `none`, `otlp`, `prometheus`, `both`. Env `OTEL_METRICS_EXPORTER` overrides. |
| `prometheus_addr` | string | `:9464` | Scrape endpoint bind address when `prometheus`/`both`. `--metrics-addr` overrides. |
| `session_labels` | bool | `true` | Stamp `session.id` / `app.name` / `user.id` on usage metrics. Set `false` to aggregate across sessions before export — for fleets where many short-lived sessions × models would blow up series cardinality. When `false`, `core_agent.session.duration` is not emitted (an aggregated wall-clock is meaningless) and the cost series' `priced` flag is the AND across sessions. |

### Trace context propagation

Every outbound HTTP the daemon makes (Vertex / Anthropic / Gemini / MCP HTTP / attach peer calls) is wrapped in `otelhttp` and stamped with the W3C `traceparent` header, threading the current span's trace ID into upstream requests. When the OTEL exporter is off, header injection still fires but produces no-op values — hosts running their own tracer above the daemon can rely on continuity without needing to enable the built-in exporter. Inbound attach requests already extract `traceparent`; the propagation change closes the outbound half of the loop.

---

## `pricing` (top-level)

Governs the pricing-catalog refresh — distinct from `model.pricing` above (per-model rate overrides). Defaults: refresh enabled, daily cadence, LiteLLM upstream.

| Field | Type | Default | Notes |
|---|---|---|---|
| `refresh` | bool | `true` | Pull the upstream pricing JSON into `~/.core-agent/pricing.json`'s external section once per day on startup. Set to `false` for air-gapped pods or any environment where outbound network is blocked / undesirable. CLI flag `--no-pricing-refresh` always wins. |
| `source` | string | `https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json` | Upstream URL to fetch. Override for mirrors or internal pricing services. The fetched JSON must match LiteLLM's schema (per-token costs + mode field). |

The refresher uses `If-None-Match` against a stored ETag so re-fetches transfer zero bytes when upstream hasn't changed. Network failures are non-fatal: the existing cache stays in place, a one-line warning ("using N-day-old cache; network: …") goes to stderr, and the session continues.

From the in-process TUI, two slash commands give operators direct control without leaving the chat:

- `/pricing refresh` — force an out-of-cycle fetch from `pricing.source` (ignores the 24h cadence). Useful right after a provider price change. Result lands in the chat scrollback: "Refresh: updated 247 models from upstream" / "Refresh: upstream unchanged" / "Refresh failed; using N-day-old cache".
- `/pricing set <model> <input_per_mtok> <output_per_mtok>` — write a per-model rate to `~/.core-agent/pricing.json`'s `manual` section atomically + rebuild the live catalog so it takes effect immediately. Example: `/pricing set gemini-3.5-flash 0.075 0.30`. The manual section round-trips intact across the daily refresh (the auto-fetcher only rewrites `external`).

Either command takes effect on the **next turn** — both the rate `/pricing` reports and the rate the running session's ledger bills at. Turns already recorded keep the price they were billed at; a refresh is not a re-pricing of history. Before v2.9 the long-lived billing paths (the REPL, the wake loop, autonomous runs, and per-session pricing under `--multi-session`) captured their rate once at startup, so a mid-session refresh moved the reported number while the bill stayed on the old rate ([#930](https://github.com/go-steer/core-agent/issues/930)).

## `url_scope`

Governs which URLs the `fetch_url` built-in is allowed to reach. Same Allow/Deny grammar as [`path_scope`](//#path_scope) but for HTTP hosts instead of filesystem paths. `Deny` always wins over `Allow`. An **empty `allow` is default-deny** — `fetch_url` is not registered as a tool at all when no allowlist is configured, so the model can't even attempt a network call without an operator-declared scope.

| Field | Type | Default | Notes |
|---|---|---|---|
| `allow` | string[] | `[]` | Host patterns. `github.com` (exact), `*.example.com` (subdomain wildcard), `*` (any host), `http://localhost:*` (HTTP + any-port opt-in). Empty patterns and `*.<suffix>` wildcards where `<suffix>` is a public suffix or single-label TLD (e.g. `*.github.io`, `*.web.app`, `*.googleapis.com`, `*.co.uk`, `*.local`, `*.internal`) are rejected on `allow` and `headers`. HTTPS by default — prefix with `http://` to allow plain HTTP for that pattern only. |
| `deny` | string[] | `[]` | Patterns that override `allow` on overlap (same grammar; suffix wildcards including public-suffix namespaces like `*.github.io` are honored on `deny`). |
| `max_body_bytes` | int | `65536` | Cap on the response body returned to the model. Per-call `max_bytes` argument can lower this, never raise it. |
| `timeout_seconds` | int | `30` | HTTP timeout per call. |
| `headers` | object | `{}` | Per-host header bundles. Map of host-pattern → header-name → value template. Values pass through `os.ExpandEnv` at request time, so rotated env vars take effect on the next fetch without a restart. Most-specific pattern wins (longer wins; exact match beats wildcard). The model **never** sets headers directly — keeps credential exfiltration off the tool-argument surface. |
| `allow_metadata_endpoints` | bool | `false` | Opts back into fetching link-local / cloud-metadata addresses (`169.254.0.0/16` incl. `169.254.169.254`, `fe80::/10`, AWS IMDSv6 `fd00:ec2::254`, IETF special-purpose `192.0.0.0/24` incl. `192.0.0.192`), which are otherwise hard-blocked in **every** permission mode regardless of the allowlist. Leave off unless you are deliberately building a metadata-service integration. |
| `proxy` | string | `""` | Outbound proxying for `fetch_url`. Empty (default) = **no proxy — the standard `HTTP_PROXY`/`HTTPS_PROXY` env vars are deliberately ignored**, because with a proxy in the path, hostname targets are resolved *at the proxy*, outside the SSRF guard's resolve-validate-pin dial. Set `"env"` to honor the env vars, or a fixed `http://`, `https://`, or `socks5://` URL to route every fetch through it. Either non-empty value is an explicit decision to delegate private/metadata SSRF policy for hostname targets to the proxy; literal-IP targets are still screened locally on the initial URL and every redirect hop. |

Worked example:

```json
{
  "url_scope": {
    "allow": [
      "api.github.com",
      "*.example.com",
      "*.svc.cluster.local",
      "http://localhost:*"
    ],
    "deny": ["*.internal.evil.com"],
    "max_body_bytes":  131072,
    "timeout_seconds": 30,
    "headers": {
      "api.github.com": {
        "Authorization": "Bearer ${GITHUB_TOKEN}",
        "Accept":        "application/vnd.github+json"
      }
    }
  }
}
```

### SSRF defenses

The allowlist matches host *names*; a second layer vets the *addresses* those names resolve to, at dial time:

- **Link-local / cloud-metadata ranges are always blocked** — `169.254.0.0/16` (including the `169.254.169.254` metadata service), `fe80::/10`, the AWS IMDS IPv6 address `fd00:ec2::254`, and the IETF special-purpose block `192.0.0.0/24` (including the `192.0.0.192` metadata endpoint some clouds use) are refused in every permission mode (yolo included), no matter what the allowlist says. The only opt-out is `allow_metadata_endpoints: true`.
- **Loopback / private / special-purpose ranges need an exact-host opt-in** — `127.0.0.0/8`, `::1`, RFC1918 (`10/8`, `172.16/12`, `192.168/16`), CGNAT `100.64/10`, IPv6 ULA `fc00::/7`, `0.0.0.0/8` and the unspecified addresses `0.0.0.0`/`::`, NAT64 prefixes (`64:ff9b::/96`, `64:ff9b:1::/48`), benchmarking `198.18.0.0/15`, broadcast, and multicast are refused **unless** the request host appears in `allow` as an exact (non-wildcard) entry. Listing `internal-api.corp:8443` explicitly opts that host in; a broad `*` or `*.svc.cluster.local` wildcard does **not** unlock private ranges.
- **DNS rebinding is closed by IP pinning** — the host is resolved once, *every* returned IP is validated (one bad IP rejects the whole set), and the connection is dialed to one of those same vetted IPs. TLS SNI and the `Host` header still carry the original hostname; only the TCP dial target is pinned. Every redirect hop re-runs the full validation + pinning.
- **Proxies are explicit-only** — with `proxy` unset, ambient `HTTP_PROXY`/`HTTPS_PROXY` env vars are ignored so hostname resolution can't silently move to a proxy outside the guard. Setting `proxy: "env"` or a fixed proxy URL delegates the hostname-target SSRF policy above to that proxy — pick a proxy that enforces its own egress rules.

Each fetch emits a `tool/fetch_url` event into the eventlog with structured metadata (`url`, `final_url`, `status`, `content_type`, `bytes`, `truncated`), so an audit query can answer "what URLs did this agent touch, when, and what came back" without parsing tool output. Composes with the [permissions gate](//#permissions) — write `permissions.allow: ["fetch_url:github.com/*"]` to gate per-host even within the URL allowlist.

What's **not** in `fetch_url` (by design):

- **No POST / forms / uploads** — GET only. Use a dedicated MCP server for structured POSTs where the operation can be schema-typed.
- **No JavaScript execution** — use the playwright MCP for dynamic pages.
- **No cookie persistence** — each call is stateless.
- **No model-set auth headers** — headers come from `url_scope.headers` + env expansion only. The model picks the host; the operator picks what auth ships with the request.

CLI conveniences (no config edit needed):

- `--allow-url-host="github.com,*.example.com"` — appends to `url_scope.allow` for the current invocation.
- `--disable-tools=fetch_url` — turns the tool off even if an allowlist is configured.

See [`fetch-url-design.md`](https://github.com/go-steer/core-agent/blob/main/docs/fetch-url-design.md) for the full decision record.

---

## `content_roots` (v2.9+)

A top-level array of **external directories to trust as additional instruction and skill scopes**. It lets a recipe run an *unmodified* external agent tree — a checkout of another repo's `agents/…` layout, for example — without vendoring a copy into `.agents/`. Nothing is added to the external tree; core-agent reads its `AGENTS.md` / `AGENTS.d/` and `skills/` in place.

```json
{
  "version": 1,
  "model": { "provider": "vertex", "name": "gemini-3.5-flash" },
  "content_roots": ["../kube-agents/agents/platform"]
}
```

- **Paths resolve relative to the agents dir** (the directory holding `config.json`), or the working directory when no `.agents/` was discovered. Absolute paths are used as-is.
- **Each root is its own trusted scope.** An `@include` inside a root resolves *within* that root; `@include`s or symlinks that escape the root are still rejected. The operator opt-in relaxes only the ban on reaching *across* trees — not confinement within one.
- **Ordering and precedence.** Instruction scopes **concatenate** in the order user → home-agents → **content_roots (listed order)** → project → per-caller, so external personas appear ahead of the project overlay. Skills follow **first-declarer-wins** at precedence **project > content_roots (listed order) > home-agents > user**, so a project skill shadows an external one of the same name.
- **A missing root is a loud error** (an operator typo shouldn't silently shrink the system prompt); a root without a `skills/` subdirectory simply contributes no skills.
- **MCP is not auto-loaded** from an external tree. Translate its servers once into the recipe's own `mcp.json`; the external tree stays untouched.

CLI convenience (no config edit needed):

- `--agents-content-dir <dir>` — repeatable; each value is an additional content root, merged after the config's `content_roots` and resolved the same way. Example: `core-agent -c .agents/config.json --agents-content-dir ../kube-agents/agents/platform`.

See [`external-content-root-design.md`](https://github.com/go-steer/core-agent/blob/main/docs/external-content-root-design.md) for the full decision record.

---

## `alerts`

Registers the webhook destinations the `alert` built-in is allowed to fire. Like `fetch_url`, the tool is **default-deny**: with no `targets` configured the `alert` tool is not registered at all, so the model can never notify an operator-unapproved endpoint. **SSRF is impossible by construction** — the tool has no arbitrary-URL argument. The model picks a target by *name* from this registry; an unknown name is rejected, not dialed.

The tool lets a headless daemon escalate — incident summaries, "I finished / I'm stuck" pings, decision notifications — without shelling out or standing up a separate MCP server.

| Field | Type | Default | Notes |
|---|---|---|---|
| `targets` | object[] | `[]` | The registered destinations. Empty → the `alert` tool is not registered. A target whose `url_env` (or `auth` env) is unset in the process is **dropped at startup** — see [Undeliverable targets](#undeliverable-targets-are-dropped-at-startup). See the per-target fields below. |
| `rate_limit_per_target` | string | `""` | Optional cap applied independently to each target. Accepts `"30s"` (one every 30s), `"1/30s"`, `"5/min"`, `"100/hour"`. Empty → unlimited. In-memory only (per process; resets on restart). |

Each entry in `targets`:

| Field | Type | Default | Notes |
|---|---|---|---|
| `name` | string | — | **Required.** Unique per registry; `[A-Za-z0-9_-]`, 1–64 chars. This is the identifier the model fires and the string the [permissions gate](//#permissions) scopes on (`alert:<name>`). |
| `kind` | string | `"webhook"` | Reserved for future transports; only `""`/`"webhook"` are accepted today. |
| `url` | string | `""` | The destination URL (http/https). Mutually exclusive with `url_env` — set **exactly one**. |
| `url_env` | string | `""` | Name of the env var holding the destination URL. Prefer this for secret webhook URLs (e.g. a Slack Incoming Webhook) so the secret lives in your secret manager, not this file. Checked at startup (an unset value drops the target) and re-resolved at call time. |
| `template` | string | — | **Required.** Payload shape: `generic`, [`switchboard`](#the-switchboard-template), or one of the three [service templates](#the-service-templates) `slack` / `discord` / `pagerduty_events_v2`. Anything else is rejected at load. |
| `conversation` | string | `""` | **Required for `switchboard`, rejected for every other template.** The gateway's conversation key — for Slack a channel ID (`C0123`) or `channel:thread_ts` to post into an existing thread. Routing config, so it lives here rather than in the model's arguments. A literal, not a `*_env`: a conversation key is not a secret. |
| `auth` | object | `null` | Optional auth header, resolved from env at call time (rotates without a restart). One of: `bearer_env` (→ `Authorization: Bearer <env>`), or `basic_env_user` + `basic_env_pass` (→ HTTP Basic). The model never sets auth — the operator picks what ships. **Required as `bearer_env`** for `switchboard` (its ingress token) and for `pagerduty_events_v2` (the integration's routing key, which is sent in the *body* — no `Authorization` header goes out for that template). `slack` and `discord` normally need no `auth` at all: the Incoming Webhook URL is the credential. |
| `description` | string | `""` | Free text surfaced to the model in the tool description so it can match the right target to the situation. |

The `generic` template posts `application/json`:

```json
{ "level": "critical", "summary": "…", "details": { "…": "…" } }
```

`details` is omitted when empty. No timestamp is included by design — the eventlog's `tool/alert` record is the authoritative time source.

### The `switchboard` template

`switchboard` posts to [go-steer/switchboard](https://github.com/go-steer/switchboard)'s outbound message API (`POST /v1/messages`) instead of straight at a chat platform:

```json
{ "conversation": "C0123", "text": "**[critical]** checkout-svc has no healthy endpoints\n- `cluster`: prod-us-east\n- `incident`: INC-42" }
```

It is a **destination class, not a service format**, which is what separates it from the [`slack` template](#the-service-templates) rather than duplicating it. One template covers every platform the gateway bridges — Slack and Google Chat today, more later — because the gateway owns the per-platform translation. So `text` is plain CommonMark: the level in bold, then one bullet per `details` entry with the key in backticks, sorted so the same alert produces the same body every time. Non-string detail values are rendered as compact JSON.

What routing through the gateway buys over a direct webhook post:

- the message lands in a **thread the gateway can address later** — edit it, append to it, roll it over as an incident develops;
- platform rendering, chunking and markdown translation are solved there once, for every platform;
- a human can **reply**, and the reply is routed back into a session rather than into a channel nobody is reading.

That last one is why the POST also carries an **`X-Agent-Session: <session id>`** header naming the session the alert was fired from, so the gateway can bind the thread it creates to that session. It is a header rather than a body field because switchboard's ingress decodes strictly (an unrecognised body field is a `400`, not a no-op), and an HTTP header is the part of a request that is defined to be ignorable when unknown — so the same binary talks to a gateway that reads it and one that doesn't. Only the `switchboard` template sends it; a third-party webhook has no business learning a session id.

Two things the load-time validator insists on, because neither can be supplied later and both otherwise fail at 3am:

- **`conversation`** — the gateway needs somewhere to put the message, and the model has no say in where that is. Whitespace and control characters are rejected: it is an opaque platform key, and switchboard rejects those too.
- **`auth.bearer_env`** — switchboard's ingress refuses to start without a token, so a target without one can only ever `401`. That token is deliberately distinct from the daemon token: different direction, different trust. Because it is a `*_env`, an unset value also **drops the target at startup** under the rule below.

```json
{
  "name": "sre-chat",
  "url_env": "SWITCHBOARD_URL",
  "template": "switchboard",
  "conversation": "C0123",
  "auth": { "bearer_env": "SWITCHBOARD_INGRESS_TOKEN" },
  "description": "the #sre-oncall thread; a human can reply here and the reply comes back into this session"
}
```

The tool stays fire-and-forget either way: it posts and reports the status code. Nothing in core-agent listens for the reply — a reply comes back through the attach API's `POST /sessions/{sid}/inject`, and the responder needs to be a **contributor** on that session to use it (see [Multi-session → ACLs](/concepts/multi-session/)).

### The service templates

`slack`, `discord` and `pagerduty_events_v2` post directly at one platform, in that platform's own wire format. They are the counterpart to `switchboard`, not a duplicate of it: a direct post reaches a channel or an incident queue and nothing comes back, whereas the gateway gives you a thread a human can reply into. Pick a service template when the destination *is* the notification; pick `switchboard` when the escalation should start a conversation.

All three take the same `level` / `summary` / `details` the model already passes, and all three render `details` in **sorted key order**, so two identical alerts produce identical bytes.

**`slack`** — [Block Kit](https://api.slack.com/block-kit) at an Incoming Webhook. A `header` block carries `[level] summary`; `details` become two-column `section` fields, ten per section:

```json
{
  "text": "[warning] checkout-svc unresolved past budget",
  "blocks": [
    { "type": "header", "text": { "type": "plain_text", "text": "[warning] checkout-svc unresolved past budget" } },
    { "type": "section", "fields": [
      { "type": "mrkdwn", "text": "*attempts:*\n3" },
      { "type": "mrkdwn", "text": "*cluster:*\nprod-us-east" }
    ] }
  ]
}
```

`text` is set as well as `blocks` because Slack uses it for the phone-notification preview — a blocks-only message previews as "This content can't be displayed". Detail keys and values are entity-escaped (`&`, `<`, `>`): they are model-supplied data, and an unescaped `<` opens a Slack link that swallows the rest of the value, so a perfectly ordinary `<none>` would render as nothing at all.

**`discord`** — one webhook embed, colour-coded by level (blue / amber / red / green for `info` / `warning` / `critical` / `resolved`). `details` become inline fields. A summary too long for the 256-character embed title is kept in full in the `description` rather than cut:

```json
{ "embeds": [ { "title": "[critical] checkout-svc has no healthy endpoints", "color": 15158332,
  "fields": [ { "name": "cluster", "value": "prod-us-east", "inline": true } ] } ] }
```

**`pagerduty_events_v2`** — an [Events API v2](https://developer.pagerduty.com/docs/events-api-v2/trigger-events/) enqueue at `https://events.pagerduty.com/v2/enqueue`:

```json
{
  "routing_key": "<from auth.bearer_env>",
  "event_action": "trigger",
  "dedup_key": "INC-42",
  "payload": {
    "summary": "checkout-svc has no healthy endpoints",
    "source": "prod-us-east/checkout-svc",
    "severity": "critical",
    "custom_details": { "replicas": 0 }
  }
}
```

Three things worth knowing before you wire it:

- **The routing key goes in the body.** Events v2 never reads `Authorization`, so core-agent doesn't send one for this template — the key you put in `auth.bearer_env` is written to `routing_key` and nowhere else. It is still `auth.bearer_env` rather than a field of its own so that an unset key **drops the target at startup** under the rule below; PagerDuty is the last destination that should be advertised to a model and then silently unable to page.
- **`level: "resolved"` needs `details.dedup_key`.** It becomes `event_action: "resolve"`, and PagerDuty has no way to know which incident to close without the key the triggering alert used. The tool keeps no state between calls, so the caller supplies it; omitting it is a tool error naming the field, not a rejected page.
- **Two details are promoted.** `details.source` becomes `payload.source` (PagerDuty requires the field; it defaults to `core-agent`) and `details.dedup_key` becomes the top-level `dedup_key`. Both are removed from `custom_details` once promoted.

Every field these templates emit is capped at the limit the service documents — Slack's 150-character header and 50 blocks, Discord's 25 fields and 6000 characters, PagerDuty's 1024-character summary — counted in characters, not bytes. Exceeding one is a rejection of the whole message, so the truncation happens here rather than at the destination; when details are dropped to fit, the message says how many.

Worked example:

```json
{
  "alerts": {
    "rate_limit_per_target": "1/30s",
    "targets": [
      {
        "name": "slack-oncall",
        "url_env": "SLACK_ONCALL_WEBHOOK",
        "template": "slack",
        "description": "on-call channel; use for anything needing a human now"
      },
      {
        "name": "pagerduty",
        "url": "https://events.pagerduty.com/v2/enqueue",
        "template": "pagerduty_events_v2",
        "auth": { "bearer_env": "PAGERDUTY_ROUTING_KEY" },
        "description": "pages the on-call engineer; use ONLY for a genuinely critical, human-required incident"
      },
      {
        "name": "audit-sink",
        "url": "https://audit.internal.example.com/hook",
        "template": "generic",
        "auth": { "bearer_env": "AUDIT_SINK_TOKEN" },
        "description": "append-only audit log; fire on every significant decision"
      }
    ]
  }
}
```

Per-target gating composes with the [permissions gate](//#permissions): write `permissions.allow: ["alert:slack-oncall"]` to let the agent fire only that target, or `["alert:*"]` for all. Auth material never appears in the tool arguments or the audited call — only the target name, level, summary, and details do, and the result carries just the status code and duration (never the response body).

### Undeliverable targets are dropped at startup

A target that reads its URL or auth from the environment is only real if that environment variable is actually set. A process's environment is fixed when it starts, so "unset at startup" means "unset for this process's whole life" — editing the Secret needs a pod restart either way.

So at startup core-agent partitions the registry:

- Targets whose `url_env`, `auth.bearer_env`, or `auth.basic_env_user`/`basic_env_pass` resolve to empty are **dropped**: they don't appear in the `alert` tool's description, and firing them returns `unknown target`.
- If *no* target survives, the `alert` tool is **not registered at all** — same default-deny shape as an empty `targets` list.
- Each drop prints a line to stderr naming the target and the variable:

  ```
  core-agent: alerts: target "oncall" is not deliverable (url_env "ONCALL_WEBHOOK_URL" is unset or empty); dropped from the alert tool
  core-agent: alerts: no deliverable targets; the alert tool is NOT registered — the agent has no escalation path
  ```

The reason is that the alternative is worse. A target that is advertised but can't fire tells the model it has an escalation path, and the model finds out otherwise at the single moment it matters — the end of an incident it couldn't resolve, with the page already assumed sent. Better for the agent to know it has no pager and say so in its summary than to believe it has one.

The call path re-resolves both URL and auth anyway, so a variable that disappears mid-process fails closed rather than sending to an empty URL or without a token.

Two consequences worth planning for:

- **A recipe's prose can't be filtered this way.** If your `AGENTS.md` or a skill says "escalate via `alert(target: "oncall")`", that instruction survives the target being dropped. Give it a fallback ("if `alert` is unavailable, put the escalation in the summary") so the turn still ends usefully.
- **Recipe validation ignores this rule.** `examples/internal/recipecheck` treats a configured target as reachable regardless of the environment, because whether the Secret is mounted is a property of the deployment, not of the recipe.

CLI convenience:

- `--disable-tools=alert` — turns the tool off even when targets are configured.

---

## `attach`

Default values for the attach-mode listener and the peer-registration client. Every field below is also exposed as a `--attach-*` CLI flag: names follow the `--attach-<kebab-case-field>` convention (`unix_socket` → `--attach-unix-socket`, `peer_hub` → `--attach-peer-hub`, `register_to` → `--attach-register-to`, `register_endpoint` → `--attach-register-endpoint`, `register_name` → `--attach-register-name`, and so on). The flag wins when explicitly set, otherwise the config value applies, otherwise the zero value. This section exists for K8s-style deployments where the same settings would otherwise be repeated on every invocation.

String fields are passed through `os.ExpandEnv` so per-pod values like `"https://${POD_IP}:7777"` can live in a shared ConfigMap and resolve to the right address at startup.

| Field | Type | Default | Notes |
|---|---|---|---|
| `listen` | string | `""` | Address the attach HTTP server binds to (e.g. `"127.0.0.1:7777"`). Empty → server off. Mutually exclusive with `unix_socket`. Implies `--session-db` at runtime (the broadcaster pumps from the event log, so a durable one is a precondition, not a preference); pass `--session-db-path` to choose where it lands. **Non-loopback addresses** (`":7777"`, `"0.0.0.0:7777"`, ...) refuse to start without authentication — set `token_file` or `token_env` (or mTLS via `client_ca`, or enforced multi-session auth). A token-less **loopback** listener, or a token-less `unix_socket`, is refused too when the agent has the `bash` tool (v3.0, [#1201](https://github.com/go-steer/core-agent/issues/1201)), because `bash` runs as the listener's own user and could approve its own permission prompts. A `readonly` listener is exempt. The opt-out is the CLI flag `--attach-allow-unauthenticated-local`, which has no config counterpart on purpose. Without `bash`, a token-less loopback listener starts and logs a loud warning. |
| `unix_socket` | string | `""` | Bind path for the Unix-socket transport (e.g. `"/var/run/core-agent.sock"`). Same SSE protocol; useful for local dev and Cloud Run sidecar shapes. The socket's directory must not be writable by the agent's user: from there the agent could move the socket aside, listen on the path itself, and collect the operator's bearer token on the next connection. A token does not help against that ([#1201](https://github.com/go-steer/core-agent/issues/1201)). |
| `tls_cert` | string | `""` | TLS server certificate (PEM path). Pair with `tls_key` to enable HTTPS. |
| `tls_key` | string | `""` | TLS server key (PEM path). |
| `client_ca` | string | `""` | CA bundle (PEM path) for client-certificate verification (mTLS). When set, clients must present a cert signed by this CA. |
| `token_env` | string | `""` | **Env var *name*** (not the secret) holding the bearer token clients must present in `Authorization: Bearer <token>`. The secret itself never lives in this file — mount it via your secret manager. Mutually exclusive with `token_file`. |
| `token_file` | string | `""` | Path of a file holding the bearer token (flag: `--attach-token-file`), read once at startup when a listener or hub registration uses it ([#1201](https://github.com/go-steer/core-agent/issues/1201)). Unlike `token_env`, the token never sits in any process environment, including the shell that launched the daemon. Surrounding whitespace and the trailing newline are trimmed. What is left must be one token with no whitespace. A regular file must not be accessible to other users: any "other" bit or group write is refused, so for a Kubernetes secret volume set `defaultMode: 0400` (or `0440` with `fsGroup`). The daemon never deletes the file. Agent file tools, `@include` and `bash` commands that name it directly are refused on it ([Keeping the table away from the agent](/concepts/multi-session/#keeping-the-table-away-from-the-agent) explains the same protection). But `bash` can reach a regular file by other spellings, so it is fully out of the agent's reach only if the agent's user cannot read that path. A FIFO or process substitution (`--attach-token-file <(pass show attach | head -n1)`) leaves nothing behind. Mutually exclusive with `token_env`. Naming either one on the CLI replaces both config values. |
| `readonly` | bool | `false` | Disable `POST /inject` and `POST /wake`. Read endpoints (`GET /sessions`, `GET .../events`) stay open. |
| `allowed_hosts` | string[] | `[]` | Additional hostnames (without port) accepted in the `Host` header and trusted as same-origin by the browser write guard on a loopback listener (`127.0.0.1`, `::1`, `localhost`). By default, a loopback listener rejects non-loopback `Host` headers with `421 Misdirected Request` to block DNS-rebinding attacks ([#1358](https://github.com/go-steer/core-agent/issues/1358)). When a local reverse proxy forwards requests to a loopback listener without rewriting `Host` — for example, AX's `ax-task-runner` `spec.http.port` pass-through behind Agent Substrate's router (`atenet-router.ate-system.svc.cluster.local`, `atenet-router.ate-system.svc`, `atenet-router.ate-system`) — list the router or ingress hostnames here ([#1497](https://github.com/go-steer/core-agent/issues/1497)). |
| `peer_hub` | bool | `false` | Enable peer-registration endpoints (`POST /peers`, `GET /peers`, `POST /peers/<id>/heartbeat`, `DELETE /peers/<id>`) on the listener — this agent becomes a discovery hub. |
| `peer_state_file` | string | `""` | Path to a JSONL file that makes the hub's registry durable across restarts ([#595](https://github.com/go-steer/core-agent/issues/595)). Snapshotted on every register/heartbeat/deregister/prune and reloaded at startup, so a hub restart doesn't blank the fleet until every peer's next heartbeat fails (a 20–60s blackout otherwise). Requires `peer_hub`; setting it without one is a startup error. Leases that expired while the hub was down are dropped rather than resurrected. The file holds registration IDs — the deregistration capability — so it is written `0600` and its directory should match. Put it on a volume that outlives the pod; a path that exists but can't be read, or a directory that can't be written, fails the boot rather than silently falling back to in-memory. |
| `register_to` | string | `""` | Hub URL this agent registers with on startup (flag: `--attach-register-to`, e.g. `"https://hub.default.svc:7777"`). Empty → no registration. Heartbeats automatically until shutdown. |
| `register_endpoint` | string | `""` | Reachable URL the hub records for this agent (flag: `--attach-register-endpoint`). Required when `register_to` is set, since the agent's own `listen` value is commonly `0.0.0.0` and not directly reachable. Typically `"https://${POD_IP}:7777"`. |
| `register_name` | string | hostname | Name to register under (flag: `--attach-register-name`). Defaults to `os.Hostname()` when empty. Name-based upsert: a restart re-uses the slot rather than orphaning the old entry. |

Worked example for a K8s deployment ConfigMap:

```json
{
  "version": 1,
  "model": { "provider": "vertex", "name": "gemini-3.7-flash",
             "vertex": { "project": "my-proj", "location": "us-central1" } },
  "attach": {
    "listen":            "0.0.0.0:7777",
    "tls_cert":          "/etc/attach/tls.crt",
    "tls_key":           "/etc/attach/tls.key",
    "client_ca":         "/etc/attach/ca.crt",
    "token_env":         "ATTACH_TOKEN",

    "register_to":       "https://core-agent-hub.default.svc:7777",
    "register_endpoint": "https://${POD_IP}:7777",
    "register_name":     "monitor-${HOSTNAME}"
  }
}
```

See [Attach mode TUI](/reference/attach-tui/) for the protocol and CLI overview, including the `--attach-token=<envvar>` flag that pairs with `token_env`.

### `attach.shutdown_timeout`

Caps how long the attach listener's graceful HTTP shutdown waits for in-flight requests after SSE streams are hung up. Duration string, must be greater than zero; omit the field to keep the default `"5s"`. This counts toward the daemon's total teardown budget — keep it comfortably under the supervisor's kill timeout (K8s `terminationGracePeriodSeconds`, default 30s).

```json
{ "attach": { "shutdown_timeout": "10s" } }
```

### `attach.max_inject_bytes`

Caps the request body of `POST /inject` and `POST /resume`, in bytes ([#1676](https://github.com/go-steer/core-agent/issues/1676)). Omit it, or set `0`, to keep the default of `65536` (64 KiB). The maximum is `131072` (128 KiB); a negative or larger value fails validation. `POST /sessions` advertises the resolved limit as `max_inject_bytes` on its 201 response ([#1678](https://github.com/go-steer/core-agent/issues/1678)) so callers can fit payloads without guessing. The ceiling bounds one request's share of a `GET /events` line: an accepted inject comes back inside one SSE line, JSON escaping can grow text up to six-fold, and the inbox can coalesce several queued injects into one turn. The attach client (`core-agent-tui` and other `attachclient` callers) reads lines up to 16 MiB. A larger body is refused with `400` `request body too large (max N bytes)`. `POST /wake` keeps its fixed 8 KiB cap. There is no CLI flag; embedders set `attach.Options.MaxInjectBytes`.

An inject is one user turn. Operator nudges are small, but a monitor that opens an incident session can send its evidence in the first inject, JSON-encoded inside the request body. 64 KiB is about 16k tokens. Raise the cap, up to 128 KiB, if your callers send more than that. The body is read into memory before it is decoded, so the cap also bounds what one request can make the daemon buffer.

```json
{ "attach": { "max_inject_bytes": 131072 } }
```

### `attach.cost_rate_limit`

Tunes the per-caller token bucket that bounds the **cost-bearing** attach endpoints — the five slash ops (`compact`, `done`, `btw`, `subagent`, `replan`), `POST /sessions`, and `pricing/refresh`. On by default; reads, `/events` streams, `/inject`, and `/wake` are never limited. Callers are the server-verified identities (bearer table, validated proxy assertion, or the single anonymous bucket in single-user mode). Over-limit requests get `429` with a `Retry-After` header.

| Field | Type | Default | Notes |
|---|---|---|---|
| `per_minute` | int | `10` | Sustained per-caller rate. `0` keeps the default; negative fails validation. |
| `burst` | int | `5` | Bucket size — how many back-to-back calls before the sustained rate applies. |
| `disabled` | bool | `false` | Turns enforcement off entirely. Prefer raising the limits over disabling on multi-session daemons. |

```json
{ "attach": { "cost_rate_limit": { "per_minute": 60, "burst": 15 } } }
```

### `attach.multi_session`

Nested under `attach`, enables the multi-tenant surface where distinct callers each drive their own session on the same daemon. See [Multi-session](/concepts/multi-session/) for the operator narrative; this table is the field reference.

| Field | Type | Default | Notes |
|---|---|---|---|
| `users_dir` | string | `""` | Directory holding per-caller overlays (`<usersDir>/<callerIdentity>/.agents/`). Empty disables the per-caller overlay path; the daemon behaves as single-user. |
| `auth.kind` | string | `""` | Authentication scheme: `bearer_table` (default when `table_file` or `token_identity` is set), `asserted_caller_header`, or `""` (single-user / no per-caller auth). |
| `auth.table_file` | string | `""` | Path to the bearer-token → identity JSON table when `auth.kind == "bearer_table"`. Read once at startup; restart the daemon to pick up a change. Each row should store `token_sha256` (from `core-agent auth hash-token`) rather than a plaintext `token`; a `token_sha256`-only table is accepted at `0644`, while any table with a plaintext `token` requires `0600` (or `0640` in an owning group). See [Multi-session](/concepts/multi-session/). |
| `auth.token_identity` | string | `""` | Instead of `table_file`: serve the daemon's attach token (`--attach-token` / `--attach-token-file`) as a one-row bearer table, authenticating as this identity. For a daemon with one client credential and nowhere to keep a `0600` table file, such as an [AX task](https://github.com/go-steer/core-agent/tree/main/examples/deploy/ax). Mutually exclusive with `table_file`; the daemon refuses to start an attach listener without an attach token. Combine with `proxy_identities` and `proxy_unprovisioned: true` so the proxy caller can assert downstream end-user identities via `X-Asserted-Caller`. See [Multi-session](/concepts/multi-session/#one-credential-token_identity). |
| `admin_identities` | string[] | `[]` | Caller identities granted the admin surface (`/sessions/*` cross-caller reads, `DELETE /sessions/{sid}` against any owner, etc.). Non-admin callers only see their own sessions. |
| `allow_non_admin_yolo` | bool | `false` | Allow non-admin session owners (`Caller.Admin == false`) to switch their session to `yolo` mode via `POST /sessions/{app}/{sid}/perms/mode`. Off by default on multi-session daemons because tool execution shares the daemon's OS user and filesystem ([#1355](https://github.com/go-steer/core-agent/issues/1355)). |
| `allow_non_admin_bash` | bool | `false` | Allow non-admin callers to approve `bash` permission prompts (`POST /sessions/{app}/{sid}/perms/respond`) or add `bash` / unprefixed any-tool allow patterns (`POST /sessions/{app}/{sid}/perms/allow`). Off by default on multi-session daemons ([#1355](https://github.com/go-steer/core-agent/issues/1355)). |
| `max_mode` | string | `""` | Caps the highest permission mode a non-admin caller may select via `POST /sessions/{app}/{sid}/perms/mode` (`"plan"`, `"ask"`, `"auto"`, `"acceptEdits"`, or `"yolo"`). Empty keeps the default ceiling (`acceptEdits` unless `allow_non_admin_yolo: true`). Setting `"ask"` or `"plan"` also blocks `acceptEdits` for non-admins ([#1749](https://github.com/go-steer/core-agent/issues/1749)). |
| `allow_anonymous` | bool | `false` | Accept requests with no caller identity as the daemon-wide anonymous user. Off by default; useful for smoke tests. |
| `default_identity` | string | `""` | Identity used when the caller doesn't present one AND `allow_anonymous` is off. Empty rejects the request. |
| `proxy_identities` | string[] | `[]` | Identities trusted to set `X-Asserted-Caller` on behalf of others (typical: a front-door proxy that has already authenticated). |
| `proxy_unprovisioned` | bool | `false` | Allow `proxy_identities` to assert `X-Asserted-Caller` identities that have no row in `users.json` (or when using `auth.token_identity`). Requires at least one entry in `proxy_identities`. Unprovisioned asserted callers receive no labels and never receive `admin_identities` privileges (`Admin` is granted only to provisioned table rows). Startup summary marks the proxy list with `(unprovisioned allowed)`. |
| `asserted_caller_header` | string | `"X-Asserted-Caller"` | HTTP header the daemon reads for the pre-authenticated caller identity when the request came from a `proxy_identities` member. |
| `session_idle_timeout` | duration | `"0s"` | Reap sessions with no activity for this long. `0s` = never reap; interactive daemons typically leave off, long-lived multi-tenant daemons might set `"30m"` to prevent unbounded growth. |

---

## `schedule` (v3.1+, #1405)

Configures in-process periodic fires behind the single fleet scheduling lease (closing [#202](https://github.com/go-steer/core-agent/issues/202)). Fires land on an anchored cadence (`anchor + k × interval`) persisted in the durable event log (`mast-scheduler:mast-ops`), so daemon restarts preserve the schedule's phase rather than resetting to boot time, and windows missed while the daemon was down advance to the next future lattice tick with `skipped=N` reported on the next fire.

| Field | Type | Default | Notes |
|---|---|---|---|
| `every` | duration | `""` | Cadence as a Go duration string (`"15m"`, `"1h"`, `"24h"`). Synonym for `interval`; must be `>= 1s`. At least one of `every` or `interval` is required when `schedule` is present. |
| `interval` | duration | `""` | Cadence as a Go duration string (`"15m"`, `"1h"`, `"24h"`). Synonym for `every`; must be `>= 1s`. |
| `jitter` | duration | `min(interval/10, 30s)` | Random offset in `[0, jitter)` added to each fire (never accumulated into the anchor). Must be `< interval`. Set `"0s"` for an exact on-the-tick cadence. |
| `prompt` | string | `""` | Instruction text appended to the `SCHEDULED {...}` envelope on each fire. |

```json
{
  "schedule": {
    "every": "15m",
    "jitter": "30s",
    "prompt": "Sweep all namespaces for pods in CrashLoopBackOff and report any new findings."
  }
}
```

---

## `monitor` (v3.1+, #1406)

Configures deterministic pre-turn collection, transition gating, outbound notifications, and operator acknowledgements for scheduled daemons.

```json
{
  "monitor": {
    "collect": {
      "tool": "lookout_diff_findings",
      "args": { "cluster": "prod-us-central1" }
    },
    "transitions_from": "lookout_diff_findings",
    "wake_on": ["opened", "re_opened", "degraded"],
    "notify": {
      "channel": "#sre-alerts",
      "endpoint": "https://switchboard.internal/api",
      "token_env": "SWITCHBOARD_TOKEN",
      "update": "timeline",
      "remind_after": "4h",
      "digest_after": "24h"
    },
    "ack": {
      "tool": "lookout_ack_finding"
    }
  }
}
```

| Field | Type | Default | Notes |
|---|---|---|---|
| `collect.tool` | string | `""` | Deterministic MCP tool executed by the runtime before waking the model on each scheduled fire. Requires `schedule.every` or `schedule.interval`. Must not be reachable by any tool-calling subagent (`CheckMonitorCollectSurface`). |
| `collect.args` | object | `{}` | Literal arguments passed to `collect.tool`. |
| `transitions_from` | string | `""` | Must match `collect.tool` when set. Parses the tool's key=value transition stream (`transition=<class> subject_key=<key> ...` terminated by `scanned=<N> findings=<M>`). Quiet cycles (`0` matching transitions) skip the model turn completely (zero LLM calls). |
| `wake_on` | string[] | `[]` | Transition edges that wake the model: `"opened"`, `"remained"`, `"closed"`, `"re_opened"`, `"degraded"`. Requires `transitions_from`. |
| `notify.channel` | string | `""` | Outbound switchboard conversation or channel identifier. |
| `notify.endpoint` | string | `""` | Base URL (`http` or `https`) of the switchboard notification endpoint. |
| `notify.token_env` | string | `""` | **Env var *name*** holding the bearer token for `notify.endpoint`. |
| `notify.update` | string | `"timeline"` | `"timeline"` (append consecutive speaking cycles to the active message; close on quiet cycle) or `"replace"` (overwrite the active message in place). |
| `notify.remind_after` | duration | `""` | Re-notify on `remained` subjects after this duration (`time.ParseDuration`). |
| `notify.digest_after` | duration | `""` | Deadman heartbeat duration (`time.ParseDuration`) after which a quiet monitor emits an all-quiet digest. |
| `ack.tool` | string | `""` | Optional MCP tool invoked when an operator posts to `POST /monitor-ack`. Receives `subject_key` and `ack_by` (derived strictly from the authenticated credential, never from the request body). Must not be reachable by any tool-calling subagent. |

---

## `a2a` (v3.1+, #1407)

Configures inbound A2A v0.3 JSON-RPC 2.0 server exposure (`POST /a2a`) on the attach listener and enriches [`/.well-known/agent-card.json`](/reference/agent-card/#a2a-v03-json-rpc-20-transport-a2aexpose-v31).

```json
{
  "a2a": {
    "expose": true,
    "skill_name": "gke-triage",
    "skill_description": "Diagnose GKE workload failures and propose remediations.",
    "input_schema": {
      "type": "object",
      "required": ["cluster", "namespace"],
      "properties": {
        "cluster":   { "type": "string" },
        "namespace": { "type": "string" }
      }
    },
    "auth": {
      "required": true,
      "scopes": ["sre:triage"]
    }
  }
}
```

| Field | Type | Default | Notes |
|---|---|---|---|
| `expose` | bool | `false` | Mount `POST /a2a` (`message/send`, `message/stream`, `tasks/get`, `tasks/cancel`) on the attach listener and advertise `"preferredTransport": "JSONRPC"` + `<external-url>/a2a` in `/.well-known/agent-card.json`. When `false`, `POST /a2a` is not mounted and the Agent Card output is unchanged. |
| `skill_name` | string | `""` | Skill identifier and display name advertised on the Agent Card and accepted by `POST /a2a` (`metadata.skill` / `metadata.skillId`). Defaults to the card/app name when empty; whitespace-only values are rejected. |
| `skill_description` | string | `""` | Human-readable description for the exposed A2A skill. Falls back to `agent.description` when empty. |
| `input_schema` | object | absent | Optional JSON Schema object validated at config load time and enforced against inbound `message/send` and `message/stream` payloads (`DataPart` or JSON-encoded `TextPart`). Rendered into the Agent Card skill's `description` so the card stays valid against the A2A v0.3.0 schema. |
| `output_schema` | object | absent | Optional JSON Schema object validated at config load time and rendered into the Agent Card skill's `description`. |
| `auth.required` | bool | `false` | Require an authenticated caller (bearer token, mTLS, or multi-session identity) on `POST /a2a` even when the listener allows anonymous requests. Unauthenticated calls return HTTP `401` with `WWW-Authenticate: Bearer realm="a2a"`. |
| `auth.scopes` | string[] | `[]` | Required caller scopes for the skill, checked against `Caller.Labels["scopes"]` / `Caller.Labels["scope"]` (comma- or whitespace-delimited; `Caller.Admin` bypasses scope checks). Missing scopes return HTTP `403`. |

---

## `vcs` (v3.2+, #1490)

Configures the forge-neutral `vcs_*` tool suite (backed by [`go-steer/core-vcs`](https://github.com/go-steer/core-vcs)) for GitOps workflows from distroless containers without `bash`, `git`, `gh`, or `glab`. When `vcs.forges` and `vcs.repositories` are non-empty, `core-agent` registers the [`vcs_*` built-in tools](/concepts/tools/#version-control-vcs_-v32-1490), withholds every `vcs.forges[].token_env` variable from child processes via `pkg/childenv`, and adds every `vcs.forges[].token_file` path to the permission gate's credential-file refusal list.

A `vcs` block in a discovered project `.agents/config.json` requires [workspace trust](#workspace-trust---trust-and-core-agenttrusted_workspacesjson). An untrusted workspace has the whole block cleared, so no `vcs_*` tool is registered from it; a config named with `-c` is operator-supplied and is used as is. Credential sources are also checked when they are read, whatever the config's origin:

- `token_file` must not resolve (through symlinks or hard links) to a protected host credential path (`~/.ssh`, `~/.gnupg`, `~/.aws`, `~/.kube`, `~/.config/gcloud`, `~/.netrc`, `~/.git-credentials`, `/etc/shadow`) or to any other file the daemon protects as its own credential or state (`attach.token_file` and `--attach-token-file`, the multi-session bearer table, the session store including a custom `--session-db-path`, `trusted_workspaces.json` or `CORE_AGENT_TRUST_FILE`), even when the forge names that file literally. A file with more than one hard link is compared with the files under the protected host directories. The call fails with `FORGE_UNAUTHORIZED` and nothing is sent.
- `token_env` must not name a variable that another setting in the same config, or the `--attach-token` flag, uses as a credential (for example `attach.token_env`), nor a model API key the daemon reads without configuration (`GOOGLE_API_KEY`, `GEMINI_API_KEY`, `ANTHROPIC_API_KEY`); startup fails with a config error. Every forge `token_env` is withheld from child processes by whichever host builds the `vcs_*` tools; `compose.Run` withholds it before it starts any MCP server.
- The trust prompt quotes forge names, endpoints and credential sources, and escapes control characters in every reason; `host` may contain only letters, digits, `.`, `-` and `_`.
- `token_file` may use `${VAR}`; validation, the permission gate and the forge client all use the expanded path.

Working copies belong to a session tree: a root session and its subagent sessions share one checkout per repository under `<workspace_dir>/sessions/<session>-<hash>/`, and other sessions of a multi-session daemon get their own; every fire of one scheduled workload reuses one. Calls on one checkout run one at a time, so a re-clone never removes a tree another call is using. This keeps sessions from replacing each other's checkouts by accident; it is not a security boundary, since all sessions share the path scope (any session's file tools can reach every checkout under `workspace_dir`) and the `.cache` object store. Nothing removes a session's directory automatically: only a `vcs_clone` of the same repository in the same session tree replaces its checkout, since a checkout may hold unpublished commits. When a session's first clone finds more than 32 session directories under `<workspace_dir>/sessions`, core-agent logs a warning naming the directory (and again each time the count doubles). Removing a session's directory by hand is safe once no session is using it; a later `vcs_clone` in that session clones afresh. A relative `workspace_dir` resolves against the same directory the permission gate uses for the path scope (the working directory). `vcs_clone` refuses a destination reached through a symbolic link below `workspace_dir`, a `workspace_dir` reached through a symbolic link inside the working directory (set an absolute `workspace_dir` to put checkouts elsewhere), and any destination inside a `.git` directory or equal to or containing the working directory, the home directory or `/`.

```json
{
  "vcs": {
    "forges": [
      {
        "name": "gh",
        "provider": "github",
        "token_file": "/var/run/secrets/vcs/github-token",
        "commit_identity": {
          "name": "platform-agent[bot]",
          "email": "platform-agent@acme.example"
        }
      },
      {
        "name": "gl-self",
        "provider": "gitlab",
        "host": "gitlab.internal",
        "ca_file": "/etc/ssl/corp/ca.pem",
        "token_env": "GITLAB_TOKEN"
      }
    ],
    "repositories": [
      {
        "forge": "gh",
        "repository": "acme/infra",
        "role": "gitops",
        "base_branch": "main"
      },
      {
        "forge": "gh",
        "repository": "acme/platform-modules",
        "role": "context"
      }
    ],
    "workspace_dir": "/workspace/repos",
    "max_clone_bytes": 268435456,
    "branch_prefix": "agent/"
  }
}
```

| Field | Type | Default | Notes |
|---|---|---|---|
| `forges[].name` | string | — | Unique handle referenced by `repositories[].forge`. |
| `forges[].provider` | string | — | `"github"` (github.com or GHES), `"gitlab"` (gitlab.com or self-managed), or `"git"` (bare smart-HTTP remote). |
| `forges[].host` | string | provider default | Custom hostname (required for `"git"`, optional for GHES or self-managed GitLab). |
| `forges[].ca_file` | string | `""` | Optional PEM CA bundle for self-managed GitLab or bare-git hosts (rejected on `provider: "github"` when `host` is unset or `github.com`). |
| `forges[].token_file` | string | `""` | Path to a file containing the forge credential token. Mutually exclusive with `token_env`; automatically refused by the permission gate if any tool call attempts to read or mention it. Must not be a protected host credential path or another daemon credential file (see above). |
| `forges[].token_env` | string | `""` | Environment variable name holding the forge credential token. Mutually exclusive with `token_file`; automatically withheld from child processes. Must not be a variable another setting uses as a credential. |
| `forges[].username` | string | provider default | Basic-auth username for smart-HTTP git operations on `provider: "git"`. |
| `forges[].proposal_url_template` | string | `""` | Optional compare URL template (`https://git.internal/{path}/compare/{base}...{branch}`) for `provider: "git"` remotes. Placeholders: `{host}`, `{path}`, `{base}` (target branch) and `{branch}` (source branch); `{target}` and `{source}` are accepted as aliases. |
| `forges[].commit_identity` | object | `{name: "core-agent[bot]", email: "core-agent@invalid.local"}` | Commit author `{name, email}` applied by `vcs_commit`. |
| `repositories[].forge` | string | — | Must reference a declared `forges[].name`. |
| `repositories[].repository` | string | — | Repository path on the forge (`owner/repo`, `group/subgroup/repo`, or URL matching the forge's host). |
| `repositories[].role` | string | — | `"gitops"` (at most one across `repositories`; default target when a `vcs_*` call omits `repository`), `"managed"` (read-write), or `"context"` (read-only: `vcs_commit`, `vcs_publish`, `vcs_propose`, and `vcs_proposal_comment` refuse with `ROLE_VCS_VERBS`). |
| `repositories[].base_branch` | string | forge default / `"main"` | Target branch for clones and proposals. Forbidden on `role: "context"`. |
| `workspace_dir` | string | `"<cwd>/.vcs"` | Directory under which `vcs_clone` materialises working trees (one per session tree, see above). Added to `path_scope`, by its resolved path as well when it is reached through a symbolic link; a relative path resolves against the working directory. |
| `max_clone_bytes` | int64 | `268435456` (256 MiB) | Maximum working-tree size allowed by `vcs_clone` (`CLONE_TOO_LARGE` when exceeded). |
| `branch_prefix` | string | `"agent/"` | Required prefix for every branch created or published by the agent (`BRANCH_NOT_OURS` when violated). Must not be empty or contain `".."`. |

---

## Discovery and merge

`core-agent` finds your config like this:

1. **Walk up** from the current working directory looking for a folder named `.agents/`. First match wins.
2. **Read** `<found>/config.json` if present. Missing file → use built-in defaults.
3. **Merge** the loaded JSON over `config.DefaultConfig()` — unspecified fields keep their defaults. Unknown fields are tolerated for forward compatibility.
4. **Validate** the merged result. Bad provider name, missing required field, or wrong schema version → fail fast at startup.

Override discovery with the CLI's `-c <path>` (or `--config <path>`) flag, which reads the file directly and treats its parent directory as the agentsDir for MCP / skills resolution.

### The walk-up inherits silently

The walk-up has no boundary other than the first hit. A `.agents/` directory **anywhere above** your working directory is picked up with no error, no prompt and no confirmation — and it brings that project's model, permission mode, cost ceilings and tool surface with it. A script that runs `core-agent` from a subdirectory of a project whose root carries a `.agents/` is running under that project's recipe, whether or not it meant to. Nothing in the run says so; it just behaves like a different agent.

To see which config actually loaded, read the [startup summary](#startup-summary)'s first line. A config that came from the walk-up is labelled:

```
core-agent: config: source=/home/me/some-other-proj/.agents/config.json (via .agents/ discovery)
```

If that path isn't the one you expected, everything downstream of it — model, permissions, budgets, skills, MCP servers — is someone else's.

The fix is to pin the config on any run that must not inherit:

```bash
core-agent -c ./.agents/config.json -p "…"
```

`--agents-dir` is **not** a substitute. The config is loaded by discovery *before* that flag is applied (see the precedence table below), so it moves the skills, plans and content roots while leaving the model, permissions and budgets behind — the half that changes what the agent is allowed to do. Pass `-c` as well.

### Where `agentsDir` comes from (v2.9.0-dev, #945)

The **agentsDir** is the directory MCP servers, skills, plans, `env.yaml` and relative [`content_roots`](#content_roots-v29) and subagent `root` paths resolve from. It is decided independently of the config's own location, in this order:

| Precedence | Source | Startup-summary label |
| --- | --- | --- |
| 1 | `--agents-dir <dir>` | `via --agents-dir` |
| 2 | `filepath.Dir(-c)` — the directory holding the file `-c` named | `derived from filepath.Dir(-c)` |
| 3 | The `.agents/` directory discovery walked up to from the cwd | `via .agents/ discovery` |

Before `--agents-dir` existed, rule 2 was unconditional: pointing `-c` at a config outside your content tree silently moved the whole tree with it, and the only workarounds were symlinks or a `cd`. Use `--agents-dir` when the two genuinely live apart — a read-only mounted config next to a writable content volume, for example:

```bash
core-agent -c /etc/core-agent/config.json --agents-dir /var/lib/core-agent/.agents --attach
```

A `--agents-dir` that does not exist, or that names a file rather than a directory, is a **fatal startup error** (exit `2`), not a warning. Everything downstream of the value fails *silently* when it points nowhere — no MCP servers, no skills, no `env.yaml`, nowhere for `record_plan` to write — so a typo would otherwise produce a daemon that starts cleanly and knows nothing.

Passing `--agents-dir` **without** `-c` while a `config.json` is discovered in a different tree is legal but prints a warning: settings then come from one tree and content from another, and the symptom (settings apply, content does not) looks like content that failed to load rather than content that was never looked for. Pass `-c` as well to say you meant it.

There is no `config.json` equivalent — the flag decides where content is read from, so it cannot itself be read from that content.

### Startup summary

Every invocation prints a compact one-line-per-item summary to stderr right after config resolution — the exact model + provider, the source of the config (`.agents/` discovery vs. `-c <path>` vs. built-in defaults), the resolved `agentsDir`, and follow-up notices for MCP servers, skills, and multi-session auth. Use this to confirm at a glance which config actually loaded when a deployment behaves unexpectedly.

```
core-agent: config: source=/home/me/proj/.agents/config.json (via .agents/ discovery)
core-agent: agentsDir: /home/me/proj/.agents (via .agents/ discovery)
core-agent: model: claude-opus-5 provider=anthropic-vertex
core-agent: mcp: 2 server(s) loaded — github(ok), grafana(ok)
core-agent: skills: 3 loaded — code-review, security-review, incident-triage
```

Structured JSON emission for machine consumers isn't wired today; if you need it, parse the stderr lines or open an issue.

Add `-i "seed prompt"` to seed the first turn of an interactive session and stay in the REPL/TUI. See the [interactive quickstart](/run/interactive/quickstart/).

---

## `agent_engine` and `memory` (v3.2+, #948)

Deployments targeting Gemini Enterprise Agent Platform / Vertex AI Agent Engine can declare a single top-level `agent_engine` resource inherited by both session storage and Memory Bank, alongside private (`agent`) and team-shared (`shared`) memory scopes in `memory`:

```json
{
  "agent_engine": {
    "resource_env": "CORE_AGENT_AGENT_ENGINE"
  },
  "memory": {
    "backend": "memorybank",
    "namespace": "prod-sre",
    "agent": {
      "id": "incident-coordinator",
      "mode": "rw",
      "write_mode": "consolidate"
    },
    "shared": [
      { "pool": "fleet-learnings", "mode": "rw", "ttl": "2160h" },
      { "pool": "approved-runbooks", "mode": "ro" }
    ],
    "preload": "off",
    "consolidate": "off"
  }
}
```

Declarative subagents in `subagents[]` or `.agents/subagents/<name>.md` frontmatter accept a `memory` block (`agent`, `agent_id`, `inherit_shared`, `shared`, `preload`) to scope each specialist's private memory (`agent_id` defaults to the subagent name) while inheriting parent `shared` pools read-only (`"ro"`) by default. Remote A2A subagents (`subagents[].remote`) accept `propagate_memory_scope: true` to forward non-secret scope metadata without exposing backend URIs.

---

## Atomic writes

`config.Save(path, cfg)` writes via temp file + `rename` so a partial write can never leave a corrupt `config.json` on disk. Use it when you build tooling that mutates config (e.g. an `init`-style command, or a `/permissions` slash command in a downstream consumer).

---

## Importing legacy `workload.yaml` bundles (v3.1+, #1402)

`core-agent config import-workload <workload-dir> [--out <recipe-dir>]` converts a legacy `workload.yaml` bundle (`workload.yaml`, `mcp.json`, `specialists/*.specialist.md`, `schemas/*.json`) into a standard `core-agent` recipe (`AGENTS.md`, `.agents/config.json`, `.agents/roots/<name>/mcp.json`, `.agents/subagents/<name>.md`, `.agents/schemas/*.json`) and validates the resulting recipe with `config.Load`:

```bash
core-agent config import-workload ./agents/sre-triage/gke-triage-f --out ./gke-triage-f-recipe
```

Key mappings:
- `tool_catalog.tools[].mutating: false` → `permissions.allow` (`mcp:<server>_<tool>*` or `spawn_agent:<specialist>`) plus `tools.policies` entries (`name`, `mutating`, `precondition`, `capture`).
- `hitl.require_approval: true` / `hitl.on_mutation: gate` → `permissions.mode: "ask"`; `hitl.on_mutation: apply` (without `require_approval`) → `permissions.mode: "allow"`; `hitl.on_mutation: dry_run` → `permissions.mode: "plan"`.
- `budget` (`max_cost_usd`, `max_turns`, `max_wallclock_seconds`, `final_report`, `soft_budget_threshold`) → `agent.max_session_cost_usd`, `agent.max_steps`, `agent.max_wallclock_seconds`, `agent.final_report`, `agent.soft_budget_threshold`.
- `builtin_tools` → `model.builtin_tools` (all three server-side built-ins default to `false` when importing a workload bundle unless explicitly enabled).
- `mode: single_session` / `multi_session` → `attach.multi_session.enabled`.
- `edge_trigger.scheduled` / `schedule` → `schedule` (`interval` / `every`, `jitter`, `prompt`).
- `a2a` (`expose`, `skill_name`, `skill_description`, `input_schema`, `output_schema`, `auth`) → `a2a` in `.agents/config.json` (defaulting `skill_name` and `skill_description` from the workload's `name` and `description` when `expose: true`).
- `specialists/*.specialist.md` → `.agents/subagents/<name>.md` (`root: roots/<name>`, `mode`, `tier`, `capability`, `output_schema`, `budgets`, `tools`, `mcp_tools`, `skills`) plus per-specialist `.agents/roots/<name>/mcp.json` scoped to the MCP servers each specialist names (leaving the main coordinator agent with no `.agents/mcp.json`; [#1498](https://github.com/go-steer/core-agent/issues/1498)), enforcing the capability-split invariant (`capability: change_executor` vs read-only diagnosers) at import time.

---

## Not in `config.json` — runtime-only flags

A handful of features are CLI-flag-only, with no `config.json` field today (consumers that want them per-project typically wrap the CLI in a script):

| Flag | Documented at |
|---|---|
| `-c` / `--config=PATH` | [Discovery and merge](#discovery-and-merge) — load `config.json` from `PATH` instead of `.agents/` walk-up discovery. |
| `-i` / `--interactive-prompt=TEXT` | [Interactive quickstart → Seed the first turn](/run/interactive/quickstart/) — submit an initial turn on startup and stay in the REPL/TUI. Mutually exclusive with `-p`; incompatible with `--no-repl`. |
| `--allow-path=PATH:MODE` | [Permissions → Path scope](/concepts/permissions/) — grant `r` / `w` / `rw` access to a tree outside project + user-home roots (repeatable). |
| `--agents-dir=DIR` | [Where `agentsDir` comes from](#where-agentsdir-comes-from-v290-dev-945) — point MCP / skills / plans / content roots at a tree the config does not live in. Deliberately not config-backed. |
| `--ask=stdin\|auto\|off` | [Library API → Prompter](/embed/api/#prompter) |
| `--session-db`, `--session-db-path`, `--continue`, `--resume [id]` | [Sessions and event log](/concepts/sessions/#cli-flags) |
| `--color=auto\|always\|never` | [Library API → Color](/embed/api/#color) |
| `--output-format=text\|json\|stream-json` | Output format for headless (`-p`) runs: `text` (default; omits the `asst › ` prefix when stdout is not a terminal), `json` (single JSON document on stdout at turn end with `text`, `stop_reason`, `model`, `usage`, `cost_usd`, and optional `error`), or `stream-json` (newline-delimited JSON event stream ending with a `type="result"` object). Rejected without `-p`. |
| `-q` / `--quiet` | Suppress startup config summary lines and the closing turn summary on stderr; errors and warnings still print. |
| `--record-to`, `--script`, `--script-strict` | [Providers → Mock providers](/concepts/providers/) |
| `--no-tui` | [Getting started → Multi-turn TUI](/run/getting-started/) — skip the Bubble Tea TUI even on a TTY (slim build / scripts / unusual terminals) |
| `--log-file=PATH` | Mirror daemon stderr diagnostics to `PATH` in addition to the terminal. Empty or `-` keeps today's stderr-only behavior. Recommended: `/tmp/core-agent.log` so startup errors (MCP init, model resolution, watchdog notices) survive the TUI's screen takeover. Opened in append mode with `0600` perms. |
| `--no-compact` | [Context management → Compaction](/concepts/context-management/) — disable automatic compaction (`/compact` slash still works) |
| `--no-checkpoint` | Deprecated alias for `--checkpoint=off` (which **is** config-backed — see [`checkpoint`](#checkpoint-v29) above). Removes `/done` and the heuristic as well as `mark_task_done`, broader than its original description implied |
| `--agentic-tools` | [Context management → Agentic tool wrappers](/concepts/context-management/) — register the `agentic_*` tool family |
| `--agentic-small-model=ID` | [Context management → Agentic tool wrappers](/concepts/context-management/) — route agentic subtasks to a cheaper model |
