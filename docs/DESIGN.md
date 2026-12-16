# core-agent: design notes

This document captures the architectural choices behind core-agent — the *why*, not the *what*. For "what is this and how do I use it" read the [README](../README.md) and the [docs site](https://go-steer.github.io/core-agent/). Read this when you're staring at a design decision that isn't obvious and want to know what trade-off motivated it.

It's intentionally opinionated and intentionally honest about what's unresolved.

---

## Goals and non-goals

### Goals

- **Be the substrate for Go agents, not an agent itself.** Provide the wiring — model providers, MCP, skills, instructions, permissions, telemetry, and a baseline tool suite — so consuming projects only have to write their domain-specific tools and product logic.
- **Match cogo's conventions.** A future maintainer who knows cogo should recognize the package layout, the dev tooling, the AGENTS.md / `.agents/` convention, and the milestone discipline. The two projects are intended to coexist; copy-pasting fixes between them should be a one-line port.
- **Stay narrow but useful.** Resist adding features that genuinely belong in the consumer (TUI, slash commands beyond `/exit`, product-specific tools). Built-in tools (`read_file`, `write_file`, `edit_file`, `list_dir`, `glob`, `grep`, `bash`, `todo`) ship by default — they're the universal floor for any tool-using agent — but everything beyond that is a consumer concern. (See "Built-in tools" section below for the rationale on this line.)
- **Make extension obvious.** The `Provider` interface, the `Option` pattern on `agent.New`, the `tools.GateToolset` wrapper — these are the shapes you want a consumer to be able to extend without reading half the codebase first.
- **Provide first-class Claude support.** ADK Go ships only Gemini and Apigee; we add Anthropic + Vertex Anthropic as the substantive new code.

### Non-goals

- **Not a finished agent.** No rich slash-command framework. No domain-specific tools beyond the generic file/shell/search/todo set. Those belong in the consumer. (An in-process TUI *does* ship now as the default TTY surface via `go-steer/core-tui` — see "Telemetry, usage, sessions" and the out-of-scope note below for why that line moved; the substrate still runs headless.)
- **Not a multi-language polyglot.** Go only. We don't try to mirror the Python ADK or the TypeScript ADK behavior.
- **Not a competitor to ADK.** We wrap ADK; we don't replace it. When ADK's `runner.Runner`, `llmagent.LlmAgent`, or `model.LLM` change shape, our adapter packages change too.
- **Not a general-purpose benchmarking suite.** No micro-bench infrastructure. Consumer-facing session evaluation *does* ship as `pkg/evals` and `pkg/evals/judge` (both `promised`) for trace extraction, trajectory/invariant checks, and LLM-as-judge grading over stored core-agent sessions; repository parity benchmarks remain internal under `internal/evals/`.
- **Not a replacement for cogo.** Cogo is a finished agent with a TUI; core-agent is the ground layer that future cogos could be built on top of.

---

## How this relates to cogo

Most of core-agent's package shapes are lifted nearly verbatim from cogo's `internal/` packages — `agent/`, `instruction/` (was `internal/memory/`), `config/`, `permissions/`, `mcp/`, `skills/`, `models/`, `telemetry/`, `usage/`, `session/`, `runner/headless.go` (was `internal/headless/`).

Why lift instead of share? Two reasons:

1. **Cogo's `internal/` is internal.** Go's `internal` rule prevents any other module from importing those packages. Cogo is a finished CLI binary, not a library; making its internals public would be a one-way door we don't want to walk through.
2. **The shapes are stable enough.** The packages we lifted have been through cogo's slice cycles and proved out in dogfood. Re-using them as the foundation for downstream projects is lower-risk than designing fresh.

The substantive new code in M1 was the Anthropic adapter — ADK Go has no Anthropic backend out of the box, and a Go agent that can't talk to Claude is a much smaller market. M2 added the Vertex backend for the same provider with no changes to the conversion code.

When fixing bugs, we should usually port between the two projects. The structure makes that mostly mechanical.

---

## Package layout + dependency rules

Arrows below mean **imports** (`A ──▶ B` means `A` imports `B`), verified against `go list ./...` at `8569e378`. Only the main packages and boundaries are shown here; for the complete generated index of every package in this repository — its kind (`library`, `main`, or `test-only`), API surface (`promised` vs `unsupported` from `dev/api-surface.txt`), and synopsis — see [`PACKAGES.md`](./PACKAGES.md).

```text
Layer 0 — Binaries (entrypoints)
  cmd/core-agent ──────────────────────────────────────────┐
    wires compose, runner, agent, attach, attachadapter,   │
    mcp, skills, instruction, telemetry, transcript,       │
    approver, tools, models, memory, statestore            │
  cmd/core-agent-tui (remote attach TUI; no pkg/agent)     │
                                                           ▼
Layer 1 — Composition & drivers (import pkg/agent)
  pkg/compose   pkg/runner   pkg/attachadapter   pkg/agent/{autonomous,background}
                                    │
                                    ▼
Layer 2 — Core runtime hub (ADK runner)
  pkg/agent
    ├──▶ pkg/tools, pkg/models, pkg/usage, pkg/eventlog, pkg/approval
    ├──▶ pkg/permissions, pkg/config, pkg/attach/wire, pkg/memory/memtools
    └──▶ leaves: pkg/auth, pkg/memory, pkg/modeltier, pkg/pricing, pkg/watchdog
  (does NOT import instruction, mcp, skills, telemetry, transcript, runner,
   attach, approver, digest, or evals — hosts and pkg/compose wire those)

Layer 3 — Capabilities & integrations
  pkg/mcp ────┐                               pkg/approver ──▶ pkg/models
              ├──▶ pkg/tools ──▶ pkg/digest ──▶ pkg/eventlog ──▶ pkg/approval
  pkg/skills ─┘                                      ▲
  (mcp ⊥ skills)            pkg/attach ──────────────┤
                              ├──▶ pkg/attach/wire   │
                              └──▶ pkg/auth          │
                            pkg/statestore/* ────────┘

  pkg/models/{anthropic,gemini,mock,profiles} ──▶ pkg/models ──▶ pkg/usage ──▶ pkg/pricing
  pkg/evals/judge ──▶ pkg/evals ──▶ pkg/approval        pkg/memory/* ──▶ pkg/memory
  pkg/instruction ──▶ pkg/childenv                      pkg/telemetry ──▶ pkg/config
  (tools, mcp, skills, approval, approver, attach, models, usage, telemetry ──▶ Layer 4)
                                                      │
                                                      ▼
Layer 4 — Policy & config foundation (no ADK, even transitively)
  pkg/permissions ──────▶ pkg/config ──▶ pkg/hooks ──▶ pkg/childenv
         │                    ├──▶ pkg/modeltier
         └──▶ pkg/childenv    └──▶ pkg/taskclass

Layer 5 — Zero-internal-import leaves
  No ADK:  pkg/auth, pkg/childenv, pkg/modeltier, pkg/pricing,
           pkg/taskclass, pkg/transcript (pkg/session deprecated alias), pkg/watchdog
  ADK:     pkg/memory (enforced leaf), pkg/recording
```

Six architectural import rules are enforced in CI by `TestImportRules` in [`internal/testutil/imports_test.go`](../internal/testutil/imports_test.go) (all six checked **transitively** against `go list -json ./...`):

1. **`pkg/permissions` does not import any ADK package (`google.golang.org/adk/v2/...`).** Policy logic stays usable in non-ADK contexts and testable without ADK; the ADK `tool.Toolset` bridge lives in `pkg/tools` (`gate.go`).
2. **`pkg/mcp` and `pkg/skills` do not import each other.** Both import `pkg/tools` for the gate wrapper, but remain independent capabilities so a consumer can wire one without the other (or neither).
3. **`pkg/permissions` does not import `pkg/models`.** The model-backed `auto` mode approver lives in `pkg/approver`, which implements `permissions.Approver` and is wired in by the host (`pkg/permissions/auto.go`, `docs/archive/auto-mode-design.md`).
4. **`pkg/attach` does not import `pkg/usage`.** Keeps the HTTP/SSE attach server decoupled from token and cost accounting (`pkg/attach/metrics.go`).
5. **`pkg/memory` stays a leaf with zero intra-module imports.** Storage backends (`pkg/memory/memorybank`, `pkg/memory/sqlfts`) and model-facing tools (`pkg/memory/memtools`) import `pkg/memory`, never the reverse (`pkg/memory/memtools/memtools.go`).
6. **`pkg/digest` does not import `pkg/agent`.** Keeps tool-output digesting usable from `pkg/tools` and `pkg/mcp` without pulling in the runtime hub (`pkg/digest/digest.go`).

In addition, `TestCrossBoundaryEdgeRatchet` in [`internal/testutil/imports_test.go`](../internal/testutil/imports_test.go) freezes existing `pkg/` → top-level `internal/` and `promised` → `unsupported` edges in [`dev/cross-boundary-edges.txt`](../dev/cross-boundary-edges.txt) so new cross-boundary imports require a stated reason and removed edges tighten the ratchet.

The `cmd/core-agent/main.go` is a *reference* composition. Production consumers write their own binary (or use `pkg/compose`) to pick which packages to wire up.

For runtime call paths across package boundaries (such as `pkg/permissions` calling `pkg/approver` through an interface wired by `cmd/core-agent`), see the code-verified flow walkthroughs under [`flows/`](./flows/):

- [one turn, end to end](./flows/one-turn.md)
- [a permission decision](./flows/permission-decision.md)
- [session persistence and resume](./flows/session-persistence.md)
- [remote attach](./flows/remote-attach.md)
- [subagent spawn](./flows/subagent-spawn.md)
- [startup wiring (`cmd/core-agent` and `pkg/compose`)](./flows/startup-wiring.md)

**Sign-off (draft — awaiting maintainer verification):** checked against `8569e378` (replace with `**Signed off:** @mastersingh24, YYYY-MM-DD, <short-sha>` on review).

---

## Multi-turn handling

We rely on ADK's `runner.Runner` + `session.InMemoryService()` to preserve conversation history across turns. The agent reuses the same `(userID, sessionID)` pair on every `Run()` call, and ADK appends the new events to the existing session.

Alternative considered: thread `Contents []*genai.Content` manually across calls (the way you'd do it without a session service). Rejected because:

- ADK's session service does this correctly already, with the right notion of "what's a turn" (handles tool-call cycles, partial events, etc.).
- Manual threading means we have to make our own decisions about how to compress / summarize history. That belongs in the consumer (or in a future M3+ work item), not in the base.
- The in-memory store is fine for v1 — REPL history dies with the process, but that's acceptable for a base library.

The marker for M3 (file-backed sessions) is in this rationale: when the time comes, plug in a `session.Service` implementation that persists to disk. The `agent.WithSession` option is already the seam.

---

## Provider interface

The `models.Provider` interface is the single extension point for adding a model backend:

```go
type Provider interface {
    Name() string
    Model(ctx context.Context, modelID string) (model.LLM, error)
}
```

Why this shape:

- **`Name()` returns the registered identity** — used by telemetry, transcripts, the resolver's error messages. We had a brief design choice between embedding `name` in the struct vs. returning a constant from each Provider type. Embedding won when M2 added `anthropic-vertex`: the same `Provider` struct now serves both the first-party and Vertex Anthropic backends, with `name` differing per construction. One `name` field, one `Name()` method.
- **`Model(ctx, modelID)` is per-call** rather than at Provider construction time. This lets one Provider serve many models without reconstruction (the Gemini provider is bound to one credential set but can return any Gemini model ID). The downside is that `Model()` may be called many times; implementations should be cheap there.
- **The registry pattern (`models.Register`/`models.Resolve`)** keeps the rest of the codebase free of provider-specific imports. `cmd/core-agent/main.go` blank-imports `models/anthropic` and `models/gemini` to trigger their `init()`s; everything else uses `models.Resolve(cfg)`.

What this *doesn't* express:

- Cost models, rate limits, caching policies — all live elsewhere (`usage/`, retry not yet implemented, `WithPromptCache` per provider).
- Streaming preferences — controlled by `agent.RunConfig` and the LLM implementation, not the Provider.
- Multi-modal support — the `model.LLM` interface ADK exposes is genai-shaped, so any provider that wants images / audio has to convert to/from genai's Part types. The Anthropic adapter currently handles only text + tool round-trip; image support is a deferred item (see "Open questions" below).

---

## Anthropic adapter (the substantive new code)

This is the hardest piece in M1, and the only piece in M2. It's worth documenting in detail.

### The job

Implement ADK's `model.LLM` interface against Anthropic's API. ADK speaks genai-shaped requests/responses (because ADK was Gemini-first); Anthropic's API is its own shape. We sit in the middle and translate.

```go
// What ADK gives us:
type LLMRequest struct {
    Model    string
    Contents []*genai.Content              // Gemini-shaped messages
    Config   *genai.GenerateContentConfig  // system, tools, temp
    Tools    map[string]any                // unused (tools live on Config)
}

// What we have to produce:
iter.Seq2[*LLMResponse, error]
// where LLMResponse carries genai.Content + usage + finish reason
```

### Conversion decisions

#### System prompt extraction

Anthropic separates system from messages — it's a top-level `MessageNewParams.System []TextBlockParam` field. Gemini treats the system prompt as `genai.Content` with role `"system"` (or in `Config.SystemInstruction`, depending on caller).

Decision: **always read system from `Config.SystemInstruction`**, not from `Contents`. Lift it to the top-level Anthropic field.

Rationale: this matches what ADK's llmagent does — it puts the system instruction on `Config.SystemInstruction`, not in the messages. If a future caller decides to inline a `Content{Role: "system", ...}` in `Contents`, our converter would currently drop it (`mapRole` returns empty for unknown roles, which causes the message to be skipped). That's a deliberate trade-off — putting system content in two places would double-count it.

#### Role mapping

Genai uses `"user"` / `"model"`; Anthropic uses `"user"` / `"assistant"`. Empty role from genai is treated as user (matches genai's defaults).

#### Tool round-trip

Three places this gets tricky:

1. **Tool declarations** (request → Anthropic). Genai puts them on `Config.Tools` (`[]*genai.Tool` with `FunctionDeclarations`). The ADK's `req.Tools` `map[string]any` is unused — the existing Gemini provider ignores it too, so we follow suit.
2. **Assistant tool-use** (response → genai). When Anthropic returns `ToolUseBlock`, we convert it to `genai.Part{FunctionCall: ...}` with the tool's `ID`, `Name`, and unmarshalled JSON `Args`.
3. **User tool-result** (request → Anthropic). When genai sends back a `Part{FunctionResponse: ...}`, we convert it to Anthropic's `ToolResultBlockParam` keyed by the original `tool_use_id`. ID preservation is critical — Anthropic enforces matching IDs.

The schema projection for tool declarations was the fiddly part. Genai's `Schema` type has many fields; Anthropic wants a JSON-schema-shaped `map[string]any`. We JSON-roundtrip the genai schema and pull `properties` + `required` out. This is robust against future genai field additions but loses any genai-specific extensions (which we don't currently need).

#### Streaming

Default to streaming (`client.Messages.NewStreaming(...)`). For each event, accumulate via `Message.Accumulate()` and yield partial `LLMResponse` per text delta. After `MessageStopEvent`, yield the final `LLMResponse` with `TurnComplete: true`, full content, usage, and mapped FinishReason.

We deliberately ignore `InputJSONDelta` events (incremental tool args) — `Message.Accumulate()` builds the final `ToolUseBlock` for us; we surface the complete tool call only when the message is done. That matches what ADK's runner expects.

#### Stop-reason mapping

| Anthropic | genai |
|---|---|
| `end_turn`, `stop_sequence`, `tool_use` | `STOP` |
| `max_tokens` | `MAX_TOKENS` |
| `refusal` | `SAFETY` |
| `pause_turn`, anything else | `OTHER` |

`tool_use` → `STOP` is correct because the ADK runner uses `STOP` + the presence of a `FunctionCall` part to know it should dispatch tools. It's not a "max-tokens-style" interruption; it's the model deliberately ending a turn at a tool call.

#### MaxTokens default

Anthropic's API requires `MaxTokens`; there's no implicit default. If `Config.MaxOutputTokens` is set, use it; otherwise default to **16,384**. That's plenty for most turns and well under the streaming SDK's HTTP timeouts.

#### Prompt caching

**On by default since #714.** Every Provider starts from `DefaultCacheOptions()` — an ephemeral `cache_control` on the last system block, plus rolling breakpoints over the tail of the conversation (up to the API's 4 markers total, 16 blocks apart). The system marker earns the discount on the stable tools+persona prefix; the history markers keep a replayed transcript from being re-billed in full every turn.

Why on: the write premium (1.25× at the 5-minute TTL) breaks even on the second request carrying the same prefix, and the agentic loop issues that request seconds later. The shape that loses is a one-shot whose prefix never recurs, which is the rare one — and core-agent's own one-shots (summarizer, checkpointer, `/btw`, tight-budget subtasks) opt out per request via `models.WithoutPromptCache(ctx)`.

Entry lifetime is `5m` by default; `model.anthropic.prompt_cache.ttl` / `--prompt-cache-ttl` selects `1h` instead (#770). The 1-hour breakpoint writes at 2× base input against the 5-minute one's 1.25×, so it pays only when turns are further than five minutes apart and the prefix recurs within the hour — the `--serve` daemon shape. Both rates are billed separately: the response reports the write split per TTL and `pricing.Rates` carries a rate for each.

Turning it off: `WithPromptCache(CacheOptions{})` for a library consumer, `model.anthropic.prompt_cache.enabled=false` in config, or `--no-prompt-cache` on the CLI. `WithCacheSystem` is deprecated but keeps its original all-or-nothing meaning: `WithCacheSystem(false)` still means no caching at all. Full rationale, including the prefix-stability audit, in `docs/anthropic-prompt-caching-design.md`.

### Things the adapter explicitly doesn't do (yet)

- **Adaptive thinking** — a positive `ThinkingConfig.ThinkingBudget` maps to enabled thinking with that budget (`convert.go`), and nothing in core-agent sets one. The adaptive thinking type isn't mapped.
- **Server-side tools** (`web_search`, `code_execution`) — we don't surface them to genai callers because there's no genai equivalent.
- **Vision / inline data** — `Part.InlineData` is currently dropped during conversion. Adding image support means mapping to Anthropic's `ImageBlockParam` (base64 PNG/JPG/etc.).
- **Stop sequences, and a guard on sampling parameters** — the adapter forwards `temperature`/`top_p`/`top_k` when a caller sets them (`convert.go`), but current Claude models (Opus 4.7 onward, Sonnet 5) reject them with a 400. So nothing in core-agent sets one: the approver did, and decided nothing on Sonnet 5 until #1212 removed it. A library consumer who sets one on such a model gets the 400. Stop sequences could be plumbed through `Config.StopSequences` in a future change.
- **Structured outputs** — `output_config.format` not exposed.
- **Citations** — not exposed.

These omissions are deliberate v1 simplifications, not architectural limitations. The adapter has the seams to add them.

### Mistakes we caught (and how)

Two failures that surfaced after the initial commit's CI run, both worth remembering:

1. **`gosec G101 false positive on `const EnvAPIKey = "ANTHROPIC_API_KEY"`.** It looks credential-like; it's not. Inline `// #nosec G101` is the canonical fix; a wholesale exclusion in `.golangci.yml` would be too broad.
2. **`int64 → int32` narrowing on token counts.** Anthropic's SDK gives token counts as int64; genai's metadata uses int32. Realistic token counts fit comfortably (~2B), but the linter doesn't know that. Inline `// #nosec G115` plus a short explanatory comment.

Don't migrate the project to "always run `gosec` on the whole tree from inside `dev/tools/lint-go --fix`" — the false-positive rate is high enough that we want each suppression to be a deliberate annotation, not a bulk silence.

---

## Vertex Anthropic (M2)

Same adapter, different client construction. The conversion code in `convert.go`, `stream.go`, and `llm.go` is provider-agnostic and unchanged between the two backends — that's the whole architectural bet of M2.

### Why a separate provider name (`anthropic-vertex` vs unified)

Considered making `anthropic` auto-detect Vertex from env vars. Rejected because:

- The signal is ambiguous. `GOOGLE_CLOUD_PROJECT` could mean Vertex Gemini *or* Vertex Anthropic. We need an explicit signal.
- Auth and billing differ. A user with both Anthropic API access and a GCP project might want to use one for some calls and the other for others. Two distinct provider names lets them pick per-config.
- Telemetry clarity. `provider="anthropic"` vs `provider="anthropic-vertex"` in transcripts and OTEL spans is more honest than a single name with an internal flag.

### Why explicit ADC (vs the SDK's `WithGoogleAuth`)

The Anthropic SDK's `vertex.WithGoogleAuth(ctx, region, projectID, scopes...)` panics if `google.FindDefaultCredentials` fails. We can't have a panic at startup when ADC isn't loadable — it makes "core-agent doesn't have GCP creds" indistinguishable from "core-agent crashed".

The fix is mechanical: we call `google.FindDefaultCredentials` ourselves, surface a clean error if it fails, and only then call `vertex.WithCredentials(ctx, region, project, creds)` which doesn't panic.

### Vertex model IDs

Vertex sometimes serves Claude under date-suffixed IDs like `claude-opus-4-5@20251101`. The bare alias often works but isn't guaranteed. We pass `req.Model` (or `cfg.Model.Name`) verbatim to the SDK, which puts it directly into the Vertex URL path. Users get to provide whatever Vertex accepts.

`DefaultModel` is `claude-opus-5-5` in both backends — good for first-party, may need an override for Vertex.

### Auto-detection deliberately off

Per the rationale above, `anthropic-vertex` is **not** part of `models.autoDetectProvider()`. Users opt in explicitly via `--provider anthropic-vertex` or `model.provider: "anthropic-vertex"` in config. M3 may revisit if a clean disambiguation env-var signal emerges.

---

## Gemini built-in tools

The Gemini Provider injects a small, opinionated set of Gemini's server-side built-in tools into every request, alongside any user-defined function declarations. The shape:

- **Default on** (no setup, universally useful): `GoogleSearch`, `URLContext`.
- **Default off** (useful but a real action surface): `CodeExecution`.
- **Not surfaced — needs upstream setup**: `FileSearch` (a `fileSearchStore` corpus), `GoogleMaps` (a Maps Platform API key), `ComputerUse` (a hosted desktop environment), `Retrieval` / `GoogleSearchRetrieval` (legacy; the latter overlaps `GoogleSearch` on modern models).
- **Not surfaced — backend-specific, no consumer yet**: `EnterpriseWebSearch` (Vertex-only, otherwise zero-setup).

### Why these three and not the others

The upstream-setup group is a footgun risk: flipping one on without provisioning the resource yields an opaque API error, not a working tool. The natural reading of "I set `WithFileSearch(true)` and it didn't work" is that the library is broken, not that the user forgot to provision a corpus. We surface these only when a consumer concretely needs them — and the toggle then has to take the resource handle as input, not just a bool.

`EnterpriseWebSearch` is the exception in that list — no corpus, no extra credentials beyond what `NewVertex` already requires. It stays off the surface because no consumer has asked, not because of a setup footgun.

`GoogleSearchRetrieval` is functionally redundant with `GoogleSearch` on modern models — keeping both as exposed toggles invites confusion.

The escape hatch for consumers who do need one of the skipped tools is straightforward: write a small wrapper around `gemini.Provider` that adds the right `*genai.Tool` entry. The conversion code is a half-dozen lines.

### Why CodeExecution defaults off

It's a real action surface. Other built-ins are passive — search returns text, URL context returns text. CodeExecution runs Python on Google's servers. That's:

- **A security consideration** for some deployment contexts. Even sandboxed code execution may be off-limits under certain compliance regimes.
- **A cost consideration** that scales differently from inference (per-second compute on top of per-token).

Both are decisions the consumer should make explicitly, not inherit silently from the default. So the rule of thumb: passive built-ins default on, active ones default off. CodeExecution is the only "active" one in this set; others can be added later under the same rule.

### Why a wrapper LLM rather than modifying the request directly

`models/gemini` builds the model via `adkgemini.NewModel(...)` and could in principle inject the built-in tools by mutating `Config.Tools` somewhere upstream. We chose to wrap with a thin `builtinsLLM` instead. Two reasons:

1. **Composability.** The wrapper is a `model.LLM` — same interface as the inner. If a future change adds a second wrapping concern (logging, retry, cost tracking), they stack cleanly: each is a wrapping layer, none of them know about each other.
2. **Locality.** The injection logic is entirely in `builtins.go`, not spread across the construction path. Future maintainers grep for "Config.Tools" and find one place that touches it.

The cost is one extra layer of indirection per call. For a streaming agent loop, that's noise.

---

## Mock providers and recording

`models/mock/` ships two credential-free `models.Provider` implementations; the recording wrapper that pairs with them lives in its own top-level `recording/` package because it's production observability, not a test fixture:

- **`echo`** (in `models/mock/`) returns the user's last message as the model response. Zero config; for "does the binary boot?" sanity tests.
- **`scripted`** (in `models/mock/`) plays back a JSONL transcript turn-by-turn. For exercising the full agent loop (tool calls, prompt construction, the disable surface) without burning API quota.
- **`recording.NewRecorder(inner, w)`** wraps any `model.LLM` and appends each turn (request + response stream) to an `io.Writer` as JSONL. Enabled in the bundled CLI via `--record-to=path` or `cfg.mock.record`; works against `gemini`, `anthropic`, `echo`, or `scripted`.

All three share the `recording.RecordedTurn` JSON shape — recording produces it; scripted consumes it. The split (`recording/` vs. `models/mock/`) keeps "real observability" out of a "mock" namespace; library callers reaching for the recorder shouldn't have to import a package called mock to record real production turns.

### Strict vs lenient

By default, the scripted provider replays in **lenient** mode — it ignores incoming requests and yields the next recorded responses in order. That's the right default for "I want to drive the loop without an API key." Opt into **strict** mode (`cfg.mock.strict` or `--script-strict`) and each incoming request's `Contents` must JSON-equal the recorded request, surfacing prompt-construction regressions as test failures. Strict deliberately skips `Config` — tool declarations legitimately drift as the agent's tool registry evolves, and we don't want every tool addition to invalidate every recording.

### Caveat: tool environment isn't recorded

Replay reproduces the LLM side faithfully. Tool execution at replay time uses the **live environment** — actual `bash` against the actual filesystem. If the environment has changed since recording, the agent feeds different tool outputs back to the scripted LLM, which still returns the next canned response regardless. This is great for testing loop shape and prompt construction; less great for bit-exact session reproduction. Recording tool outputs alongside LLM turns would close the gap, but adds a much larger surface (which tools? all of them? what about side effects?) and is deferred until a concrete test scenario asks for it.

---

## Built-in tools

`tools/` ships eight general-purpose tools — `read_file`, `write_file`, `edit_file`, `list_dir`, `glob`, `grep`, `bash`, `todo` — six lifted from cogo's `internal/tools/` plus `glob` and `grep` added later. The bundled CLI enables them all by default; library callers opt in via `tools.Build(cfg, gate, tools.Default())` (or pass a custom `BuiltinTools` instead of `Default()` for fine-grained control). `--no-builtin-tools` on the CLI disables the lot.

### Why we ship them (reversing M1's "narrow base" decision)

When we shipped M1, the rationale was "consumers add their own tools." That argument was weaker than it sounded. Three things forced a rethink:

1. **Inconsistency.** core-agent already ships a lot of opinionated machinery — the permission gate, MCP integration, skills loading, the Anthropic adapter, AGENTS.md loading. Drawing the line *just* before tools was inconsistent — it forced consumers to either copy a thousand lines of non-trivial code from cogo (with output capping, atomic writes, gate integration, the bash denylist) or write fresh.
2. **Universality.** Every coding agent, task-execution agent, or workspace-aware agent needs at minimum `read_file` + `write_file` + `bash`. The friction of "core-agent talks but can't act" is real and ships per-consumer.
3. **Cleaner downstream stories.** The Scion adapter (the next thing built on core-agent) would otherwise re-lift the same tools into `extras/scion-agent/internal/tools/`. Now it's a thin Scion-shaped wrapper around `tools.Build(cfg, gate, tools.Default())`.

### What's in scope vs. not

In scope (lifted from cogo):
- File ops: `read_file` (with offset/limit), `write_file` (atomic), `edit_file` (single-occurrence string replace), `list_dir` (sorted).
- Shell: `bash` (`/bin/sh -c` with timeout, `bash` denylist enforced via `permissions.Gate.CheckBash`).
- Plan tracking: `todo` (in-process store; `TodoStore.Items()` exposes a defensive copy for hosts that want to render plan progress).

Out of scope:
- **Web tools** (`web_fetch`, `web_search`) — Gemini's built-in `URLContext` and `GoogleSearch` cover this for Gemini-backed agents. For Anthropic-backed agents, Anthropic's `web_search` server-side tool is surfaced via `models/anthropic.WithWebSearch(true)` (off by default — per-search billing, treated as an active surface). `web_fetch` and other Anthropic server-side tools (code_execution, text_editor, memory, bash) aren't surfaced today; add them under the same `BuiltinTools` struct when a consumer needs one.
- **Glob / grep** — shipped (`tools/glob.go`, `tools/grep.go`). Stdlib-only implementations: `filepath.WalkDir` + `filepath.Match` for glob; `regexp` (RE2) + `bufio.Scanner` for grep. Hidden-dir skip set (`.git`, `.svn`, `.hg`, `node_modules`, `vendor`) and no symlink follow. Both default-on in `tools.Default()`. The `**` recursive-glob shorthand is not supported — pass an explicit `path` for the walk root, or use grep's recursive walk for "find me all .go files mentioning X." Adding `bmatcuk/doublestar` for `**` was rejected to keep the dep graph stdlib-only.
- **Subagent tool** — deferred to M3.

### Why default-on at the CLI but explicit at the library

The bundled `cmd/core-agent` is the "out of the box" experience and needs to be useful. It calls `tools.Build(cfg, gate, tools.Default())` unconditionally (unless `--no-builtin-tools`). Granular per-tool disable is exposed two ways: `--disable-tools=bash,write_file` on the CLI, and `tools.disable: ["bash"]` in `.agents/config.json`. The two compose by union — anything disabled in either path is off — and both validate names against `tools.BuiltinToolNames()` so typos fail at startup rather than silently leaving a tool on.

The library (`agent.New`) does *not* auto-include tools. Two reasons:
- The agent layer doesn't have the gate or config dependency. Adding it would force every `agent.New` call to know about both, which would couple the agent to the permissions package even for consumers who don't want tools.
- Library callers know whether they want tools or not. One extra line — `agent.New(m, agent.WithTools(reg.Tools))` — is fine. The convenience matters more for the CLI, where users don't write code.

This differs from the Gemini built-ins pattern (which is default-on at the Provider layer) because the Provider already has its credentials; the agent doesn't have the gate.

### Why ungated tools aren't a thing

`tools.Build` rejects a nil gate. We don't ship "no-permission" tools because:
- The bash denylist needs the gate for the non-overridable `rm -rf /` refusal.
- File tools need the gate for the path-scope check (which is what makes "agent only operates inside the project root" actually true).

Skipping the gate would mean the security model falls apart silently. If a consumer genuinely wants ungated tools, they can construct them by calling `bashFunc`, `readFileFunc`, etc. with a permissive `permissions.New(permissions.Options{Mode: permissions.ModeYolo})` — but there's no shorter path.

### Why `Registry.Todo` is exposed

Cogo's pattern: the registry returns a `*TodoStore` alongside the tool list. This lets a host render plan progress (e.g. a `/todo` slash command) without round-tripping through the model. Cheap to keep; useful when a TUI is built on core-agent later.

---

## Autonomous runs

`agent.RunAutonomous` is the multi-turn driver for unattended use (batch jobs, CI tasks, scheduled workers). `tools.NewLifecycleTool` is the generic status emitter the model uses to signal state ("thinking", "blocked", "done", custom). Both ship as a unit because they share a model: the driver registers a single-state lifecycle tool internally as its termination signal.

### Why a driver in the library, not "10 lines of consumer code"

The parked autonomous doc claimed across-turn looping was ~10 lines a consumer could write themselves. It's not — once you actually ship it, you find yourself wanting:

- Run-level budgets (turns / tokens / cost / wallclock — `MaxSteps` in the agent config is per-turn, not per-run).
- Per-turn timeout that's distinct from total wallclock so a single rogue turn can't stall the whole run.
- A failure policy hook so retries land on transient transport errors but permanent errors still abort.
- Usage rollup that keeps the run-level totals separate from the per-turn `usage.Tracker` rows.
- A clean termination gesture from the model that's not "watch for a marker phrase in the text" (brittle; the model can hallucinate the marker).

Putting these in the library means there's one correct implementation and one place to change when budget semantics need to shift. Consumers who want a different loop shape (orchestrator-driven turns instead of an internal loop) can still call `agent.Run` directly; the driver doesn't preclude that.

### Constructor pattern, not `*Agent` instance

`RunAutonomous(ctx, build func(extraTools []tool.Tool) (*Agent, error), goal, opts...)` takes a constructor rather than an `*Agent`. The driver injects the internal `report_done` tool through `extras` so it composes with the consumer's tools without mutating a shared agent. The alternative — `agent.WithExtraTools(...)` plumbing on `agent.New` — pollutes the agent's surface for a feature only the driver needs. The constructor approach also makes it natural to construct a fresh agent per run when a consumer wants no shared session state across runs.

### Lifecycle tool is separate from the driver

`tools.NewLifecycleTool` ships as its own building block — orchestrator adapters (Scion, the AX adapter on the private `axplore` branch) wire it for "I'm thinking / blocked / done" emission back to their UI even though they don't use `RunAutonomous` (they have their own loop). The driver uses it internally as its "done" signal but the tool isn't autonomous-only.

### What's deferred (and why)

- **Pause / resume mid-turn.** The between-turns half is no longer deferred — it shipped in v2.9 as a gate on `*agent.Agent` (`Pause` / `Resume` / `ResumeWith` / `InterruptAndHold` / `PauseState`), driven by the operator hold in [`operator-interrupt-design.md`](operator-interrupt-design.md). The consumer ask this was waiting for arrived: an operator watching an autonomous loop go wrong had no state in which the agent was deliberately parked, so a cancel was always followed by the loop walking straight into the next turn. Mid-*turn* suspend is still deferred and still for the original reason — there is no safe suspend point inside a model call, and ADK exposes no recoverable interruption points — so `InterruptAndHold` cancels the turn rather than freezing it, and a plain `Pause` lets the in-flight turn finish rather than reporting "paused" while tokens keep burning.
- **Crash-resume.** Tracked under the eventlog plan (`docs/eventlog-plan.md`) Phase 3. Phase 1 (plug-in `session.Service`) and Phase 2 (`eventlog/` package + durable backend) have shipped; Phase 3 wires `RunAutonomous` to checkpoint events and adds `ResumeAutonomous`.
- **`--autonomous` CLI flag.** Bundled `cmd/core-agent` is REPL / one-shot. Long-running autonomous use is a library / script concern. Add the flag if a consumer asks; until then it's just a wrapper with no value-add.

---

## Durable sessions and audit/replay event log

`eventlog.Open(ctx, dialector)` returns a `*Handle` bundling an ADK `session.Service` with a `Stream` over the `agent_eventlog` overlay table. Wire into an agent via `agent.WithEventLog(handle)`; every event the runner emits is persisted with a monotonic seq, queryable via `Stream.Since(fromSeq)` and live-tailable via `Stream.Watch(fromSeq)`.

### Why we wrap ADK's database service rather than rebuild

ADK ships `google.golang.org/adk/session/database` — a full GORM-backed `session.Service` that handles `events`, `sessions`, `app_states`, `user_states` tables across SQLite/MySQL/Postgres dialectors with `AutoMigrate`. Rebuilding this from scratch would duplicate ~500 lines of state-management plumbing (cross-session app/user state, `_adk*` prefix filtering, cascade deletes) for no gain. We let ADK own the heavy schema and add a thin `agent_eventlog` overlay table whose `seq INTEGER PRIMARY KEY AUTOINCREMENT` column gives the AX-style "everything since seq N" semantics ADK doesn't expose.

### Two tables, eventually consistent

`AppendEvent` writes to ADK's events table first (so the event has its assigned ID), then to our overlay so it picks up a seq. The overlay has a unique index on `event_id`, so a retry after a transient overlay-write failure is a no-op rather than a duplicate. Since #976 the two rows commit in one transaction: a GORM after-create callback runs the overlay insert inside ADK's own `AppendEvent` transaction (`pkg/eventlog/atomic.go`), on the one `*gorm.DB` both layers share via ADK's `NewSessionServiceFromDB`. The unique index still makes a retry on the fallback path idempotent.

### Why pure-Go SQLite (`glebarez/sqlite`)

CGO-free builds matter for the bundled CLI and the adapters: cross-compilation, smaller release artifacts, no libc divergence between build and run hosts. `glebarez/sqlite` wraps `modernc.org/sqlite` (a faithful Go port of SQLite) so we keep `CGO_ENABLED=0` builds working. The performance trade-off vs. `mattn/go-sqlite3` is real but not load-bearing for agent workloads (per-event writes are bounded by LLM round-trip latency, not DB throughput).

### Why polling for `Watch`, not native push

PostgreSQL `LISTEN/NOTIFY` and SQLite's `update_hook` would give push-based subscribers with lower latency, but each adds either driver-specific code (and CGO for SQLite) or a separate notification channel to maintain. A 200ms polling default keeps Watch portable across dialectors and adds a knob (`WithWatchInterval`) callers can tune. If a consumer concretely needs sub-100ms tail latency we add native push; until then, polling is the right floor.

### What's deferred to Phase 3

- **Crash-resume for `RunAutonomous`.** Checkpoint events emitted per turn boundary, plus a `ResumeAutonomous(...)` API that reads the latest checkpoint and continues from the next turn. The durable foundation is shipped; this is the consumer-facing endpoint.
- **Subagent runner refresh (Phase 4).** Replaces the current subagent plan's `tool/agenttool` wrapping with a custom branch-scoped runner so subagent events stream live into the parent's event log instead of being dropped on the floor.

---

## Adapters (`extras/`)

The library is the foundation; the bundled CLI is a reference. *Adapters* are the third layer: opt-in binaries that embed core-agent and translate it to a specific runtime's lifecycle contract. They live under `extras/` so the core packages stay free of runtime-specific concerns.

### Why a separate directory rather than a separate repo

A separate repo would be more honest about the dependency direction (the adapter depends on core-agent, not the other way around). We picked `extras/` for v1 because:

- **Tight feedback loop.** Adapters exercise core-agent's public API the way real consumers will. Keeping them in-tree means a breaking API change shows up immediately in the adapter's CI rather than weeks later when someone bumps a tag.
- **One-PR workflow.** A change that requires a small core-agent API tweak plus the adapter that needs it can land in one PR. With separate repos, you're juggling tag bumps and replace directives.
- **Discoverability.** A user reading the README sees "core-agent has an adapter for Scion" without going hunting.

The cost is the appearance of bloat — `go install ./...` builds the adapter too. We accept that. Adapters that grow large enough to deserve their own repo can be moved out without API change (the public surface stays in `agent/`, `tools/`, etc.).

### What goes in an adapter

An adapter owns:

- The **binary** (`main.go`) that wires core-agent's library together with runtime-specific glue.
- The **lifecycle plumbing** for that runtime — Scion's `agent-info.json` writer, k8s's pod-status emitter, A2A's message envelope, etc.
- The **packaging** (Dockerfile, manifest templates, k8s YAML) needed to deploy the binary.
- Its own **README** explaining build + deploy.

An adapter does *not* fold runtime-specific knowledge back into the core packages. If an adapter wants a hook that core-agent doesn't expose (e.g. ADK callbacks for control-flow interception), the adapter either inspects the existing `agent.Run()` event stream or that hook gets promoted to core-agent's public API only when a second adapter needs it. We avoid speculative API surface.

### Scion integration (no adapter binary)

[Scion](https://github.com/GoogleCloudPlatform/scion) runs stock `cmd/core-agent` — no adapter binary. Two features cover the Scion contract:

- **`pkg/hooks`** — config-driven shell-command dispatch on tool/model/turn boundaries. Consumers wire `sciontool hook --dialect=core-agent` into `.agents/config.json` to update Scion's `$HOME/agent-info.json` transient-activity display. The mechanism is general-purpose — any consumer can use it for custom telemetry, notifications, etc.
- **`sciontool_status` built-in tool** — auto-registered when `sciontool` is on `PATH`. The model calls it to signal sticky lifecycle states (`ask_user`, `blocked`, `task_completed`, `limits_exceeded`).

The Scion-side harness bundle (config.yaml, dialect.yaml) is staged at `extras/scion/` until Scion upstream adopts it under its own `harnesses/core-agent/`. Full docs: [Scion adapter]({{< relref "/docs/reference/scion-adapter.md" >}}).

Historical note: an earlier `extras/scion-agent/` adapter binary duplicated `cmd/core-agent`'s config-load / agent-build wiring purely to add these two Scion-shaped features. Moving them into the main binary (behind opt-in config and PATH-conditional registration) eliminated the duplication.

---

## Permission gate

### Three modes (`ask` / `allow` / `yolo`)

Lifted from cogo unchanged. The mode set is deliberate:

- `ask` — interactive, prompts via `Prompter`. The default — you should not be running an agent with arbitrary tool access without explicit consent on each call.
- `allow` — non-interactive, allowlist-only. Anything not on the allowlist is rejected without prompting. The right mode for CI / batch / scripted runs.
- `yolo` — proceed unless the bash denylist or a deny-pattern fires. Local dev convenience.

We don't have a fourth mode like "deny everything". That would be `allow` mode with an empty allowlist, which already works.

### Why bash denylist is non-overridable

Even `yolo` mode can't run `rm -rf /` or `dd if=... of=/dev/sda`. The denylist is hard-coded in `permissions/denylist.go`. The reasoning:

- These are universally destructive actions with no legitimate non-test use case in an agent loop.
- Putting them behind a config knob means someone, somewhere, will turn the knob off and lose data. Better to make the refusal absolute and force the user to bypass it deliberately (i.e. by editing core-agent itself).
- The list is small and surgical. It refuses the exact patterns most likely to happen by accident.

The denylist intentionally *doesn't* try to be a complete bash sandbox. It's a safety net for the worst patterns, not a security boundary. Real isolation requires a sandbox (container, VM, etc.).

### Path scope

File tools may only touch the project root + user home + explicit allowlist. Out-of-scope access either prompts (in `ask` with a Prompter) or fails.

The reason path scope sits *next to* the policy gate rather than inside it: scope is a per-tool-class concept (file tools care, bash doesn't). Combining them would force every tool to know about path scope. Keeping them separate lets `CheckGeneric()` (used by MCP and skills) skip the scope check and lets `CheckFileRead` / `CheckFileWrite` apply it.

### Decision granularity

`Decision` has five values, not two. The expensive design decision was `DecisionAllowSessionTool` — "trust this tool entirely for the rest of the session". Without it, agents that read many files (one of the most common patterns) would re-prompt on every read. With it, the user can grant trust once and never see another modal for that tool.

The cost: `AllowSessionTool` short-circuits the path scope check too. That's deliberate — once you trust a tool, you trust it for any path. But it's a real escalation; document it in any UI that surfaces the choice.

### No Prompter in cmd/core-agent

The bundled CLI ships with `Prompter: nil`. That means `ask` mode in the REPL fails closed if any tool needs gating. Consumers building real interactive frontends supply their own Prompter (terminal, modal, Slack bot, whatever).

This is a deliberate v1 simplification — building a good terminal Prompter is non-trivial (cursor handling, multi-line, etc.) and would commit core-agent to a particular UI shape. Better to leave it to the consumer and use `mode: yolo` or pre-baked allowlists for the REPL out of the box.

---

## MCP integration

### Tool namespacing

Every MCP tool from server `<name>` becomes `<sanitized_name>_<tool>`. Why:

- **Collision avoidance**: an MCP filesystem server's `read_file` doesn't shadow a consumer-provided `read_file`.
- **Gemini compliance**: function names must match `[A-Za-z0-9_]{1,64}`. Server names with hyphens or dots get sanitized.

We use `_` not `.` because `.` would fail Gemini's regex.

### Env-var interpolation

`mcp.json` supports `${env:NAME}` placeholders in `env` values (stdio) and `headers` values (http). Resolved at server-start time from the parent process's env.

Why not full Go template syntax? Two reasons:

- The use case is narrow — secrets in headers and env values. Full templating invites abuse.
- It's the same syntax users see in `dotenv` files and most CI systems. Familiar.

Unset variables expand to empty strings. That's deliberate — matches shell behavior, fails closed for tokens.

### Per-server failure isolation

A stdio server whose binary doesn't exist, or an HTTP server that 404s, surfaces as `Status: error` on its `Server` record. The agent continues with whichever servers came up cleanly. We don't fail-fast on bad MCP config because we want one broken server not to lock the user out.

The host (the consumer's binary or `cmd/core-agent`) is responsible for surfacing per-server status to the user. The bundled CLI prints a one-line stderr warning per failure; richer hosts can render a `/mcp` view.

### No reload

Currently `mcp.json` is read once at startup. Picking up an edit requires a process restart. A `/reload` slash command in a host could call `Server.Close()` on every old server, then re-run `mcp.Build()` — the API supports it, we just don't expose a workflow.

### Stdio child shutdown

Stdio MCP children get SIGTERM, then SIGKILL after 3 seconds. That's the standard "polite then forceful" pattern. The 3-second window is somewhat arbitrary but matches what most tools do. Long enough for a graceful exit, short enough that a process leak doesn't hold the parent process hostage.

---

## Skills loading

The format we adopted is Anthropic's published `SKILL.md` format — YAML frontmatter (`name`, `description`) plus a markdown body. The body is the prompt content the agent reads when it invokes the skill.

Why this format and not invent our own:

- **It exists**, with a published spec.
- **It's portable**: a user with existing SKILL.md bundles drops them in unchanged.
- **The frontmatter is minimal** — just enough metadata to surface name + description to the agent.

ADK ships a `skilltoolset` package that does the loading. We pass `os.DirFS(skillsDir)` as the source and the rest is upstream code.

Lazy loading: bodies aren't read until a skill is invoked. Cold-start stays fast even with large skill libraries. Trade-off: a malformed body in a skill that's never invoked won't surface until it is.

Permission gating: skill invocations go through the gate under the `skill` namespace. Allowlist patterns look like `skill:my-skill`. Same shape as MCP gating.

**Runtime requirements (`requires:`).** The one place we extend the published frontmatter. The published image is distroless — no shell, no `kubectl`, no `gcloud` — and a skill naming those loaded happily and then told the model to do something impossible. We fixed that twice as instances (#644, #674) before fixing it as a class: a skill may declare `requires: [shell, kubectl, gcloud]`, and one whose requirements this runtime cannot meet is withheld from the toolset entirely and named on stderr at startup.

Three decisions worth recording:

- **`shell` asks whether the `bash` *tool* is registered**, not whether a shell binary exists. Both instances were builds that disabled the tool on machines whose `/bin/bash` was right there.
- **It is a capability, not a permission.** `allowed-tools` says what a skill may use; `requires` says what must exist for the body to be worth serving. Merging them would make a satisfied requirement into a grant.
- **The key is stripped before the ADK parser sees it.** ADK decodes frontmatter with `KnownFields(true)`, so an unrecognised key fails the parse for the whole bundle. The requirement scan reads the raw `SKILL.md` one layer below the sanitizing wrapper — which also means it resolves overlay precedence, so a project skill shadowing a user-global one contributes its own requirements.

---

## CLI shape (`cmd/core-agent`)

The bundled CLI is a *reference* implementation. Two modes:

- **`-p PROMPT`**: one-shot. Stream partial text to stdout, tool-call summaries to stderr, exit. The shape every agent CLI of this era has.
- **No `-p`**: REPL. Read a line, send through `agent.Run()`, stream back. Same session ID across the loop so ADK preserves history. Built-in commands: `/exit`, `/quit`, EOF.

**Update (v2.x):** the original v1 stance below ("no TUI, `/exit` only") has since been reversed. `cmd/core-agent` now launches an in-process Bubble Tea TUI (via `go-steer/core-tui`) as the default TTY surface, with `--no-tui` for the line REPL and a `-tags no_tui` slim build that drops the TUI tree entirely, plus a broad slash-command set (`/model`, `/permissions`, `/compact`, …). The headless one-shot (`-p`) and REPL modes below are still the substrate contract; the TUI is layered on top, not baked into the base loop. The original rationale is kept for the record:

Why no Bubble Tea / TUI: belongs in the consumer. The base library should be runnable headless; a TUI is a presentation choice.

Why no slash-command framework: same reasoning. `/exit` is the minimum viable. Anything richer (e.g. `/model`, `/permissions`) requires interactive UI shapes that are consumer-specific.

---

## Telemetry, usage, sessions

Three small packages, each lifted from cogo unchanged.

- **`telemetry/`** — OTEL setup. Off by default (no spans). Console mode for local debug, OTLP for production. The one gotcha worth knowing: ADK's `telemetry.New(...)` returns providers but does NOT install them as OTEL globals. We call `providers.SetGlobalOtelProviders()` explicitly. Without that, ADK's instrumentation runs against the noop tracer and you wonder why nothing's being emitted.
- **`usage/`** — per-turn token + cost tracker. Pricing is a layered catalog (`pkg/pricing`, a re-export of core-models' shared `pricing` package since the core-models v0.13.1 bump): a built-in table covering the Gemini and Anthropic families plus OpenAI, xAI and Vertex AI partner models by backend, regenerated weekly in core-models and refreshed daily from LiteLLM at runtime, with long-context rates, with per-turn cost attribution incl. cache-read/write buckets. (The v1 "Anthropic returns zero pricing" state is long gone; consumers can still override per-model via `cfg.Model.Pricing`.) One known gap: models absent from the catalog currently attribute as `$0` rather than "unpriced" — tracked in the cleanup milestones.
- **`session/`** — transcript persistence. One-shot writes a JSON file under `.agents/sessions/`; REPL doesn't (because in-memory ADK sessions don't survive process exit anyway).

---

## What's deliberately out of scope (and why)

Each of these was considered and rejected for v1. The rationale matters because future M3+ work will keep relitigating these.

> **Update (v2.x): several of these have since shipped.** This section is
> kept as the historical v1 record — the rationale still explains *why*
> each was deferred — but the **Status** line on each item reflects the
> current reality. Don't cite an item here as evidence something is
> unshipped; check the Status line and the README/site first.

**Subagents** — a `WithSubagents([]*Agent)` option that registers each subagent as a synthetic tool. Marker is in `agent/agent.go`. Reason for deferral: cogo doesn't have it yet, and the right shape depends on whether you want subagent-as-tool (Anthropic-style) or ADK's native sub-agent transfer. Pick the shape based on the first concrete consumer that needs it.
**Status: SHIPPED.** Background subagents with branch isolation, budgets, and spawn/stop/report tools live in `pkg/agent/background*.go` (results are pushed back to the parent via `[Background reports]`; the earlier `list_agents`/`check_agent` poll tools were folded in #625).

**Bubble Tea TUI** — would commit core-agent to a particular UI library and pull in ~30 transitive deps. Belongs in the consumer.
**Status: SHIPPED (in the consumer, then adopted as default).** The TUI lives in the separate `go-steer/core-tui` module and is wired in as the default TTY surface via `internal/coretuiremote`; a `-tags no_tui` slim build drops it. The "particular UI library" concern was resolved by keeping the TUI out-of-tree behind an attach adapter.

**File-backed session service** — `session.InMemoryService()` works for v1. For long-lived agents the right answer is a `session.Service` implementation that persists to BoltDB or SQLite. Drop it in via the (currently hard-coded) session service field on `runner.Config` — that field gets a `WithSessionService` option when this lands.
**Status: SHIPPED.** `pkg/eventlog` provides durable sessions + audit log over SQLite/Postgres/MySQL with `Since`/`Watch` replay and crash-resume; `agent.WithEventLog` / `WithSessionService` are the seams.

**Slash-command framework** — anything richer than `/exit` requires interactive UI semantics that vary by host. Best to let consumers add their own.
**Status: PARTIALLY SHIPPED.** A broad slash-command set ships in the TUI/attach surface; the substrate loop itself still stays UI-agnostic.

**Anthropic feature coverage** — extended thinking, structured outputs, server-side tools, vision, prompt caching beyond the simple `WithCacheSystem` toggle. All require small, well-bounded additions to the Anthropic adapter. None block v1 use.
**Status: PARTIAL.** Prompt caching is wired end to end (system + rolling history breakpoints, on by default, #714) as is the `WithWebSearch` server-side tool; **extended thinking is NOT round-tripped and currently breaks tool loops on thinking-default models — see the correctness cleanup milestone.** Vision/structured-outputs remain unshipped.

**Auto-detection for `anthropic-vertex`** — env-var overlap with Vertex Gemini makes this risky. Possible solution: fire only when `ANTHROPIC_VERTEX_PROJECT_ID` is set without `GOOGLE_API_KEY`. Worth doing once the env semantics are designed deliberately, not as a follow-on.

**Built-in tools** — bash, read_file, write_file, edit_file, grep, list_dir. Cogo has these in `internal/tools/`. We deliberately don't ship them. Reasoning: they're consumer policy as much as code (output capping per tool, security model, etc.) and we want each consumer to make those choices explicitly. The seam (`agent.WithTools`) is sufficient.
**Status: SHIPPED — decision reversed.** The full built-in suite now ships in `pkg/tools` (default-on at the CLI, explicit at the library). See the "Built-in tools" section above for the reversal rationale.

**CLI for everything cogo's CLI does** — `init`, `migrate`, `models`, `mcp`, `skills`, etc. Cogo's `cmd/cogo` has dozens of subcommands. Our `cmd/core-agent` has one (REPL with optional `-p`). Same reasoning: a base library shouldn't dictate CLI ergonomics.
**Status: STILL OUT OF SCOPE** (though `cmd/core-agent` has grown many flags; see the "reference CLI has become a second library" note in the substrate cleanup milestone).

---

## Open architectural questions

These aren't blockers for any specific milestone but they're worth thinking about before they ossify:

### Should the `Provider` interface know about pricing?

Today `usage/pricing.go` has a hard-coded table keyed by model ID. Provider-specific pricing logic (e.g. Vertex's region-dependent rates, Anthropic's prompt caching discount) doesn't fit cleanly. Two paths:

- Extend `Provider` with `Pricing(modelID) Pricing` — providers express their own rates.
- Keep pricing centralized and let consumers override per-model.

We picked option 2 for v1. If the hard-coded table grows past ~10 models or if Vertex region-pricing matters, revisit.

### How should `Prompter` be wired?

Today it's an interface with one method (`AskApproval`). For richer interactions (e.g. "elicit a value with a schema", "show a multi-choice picker"), the interface would need to grow. Should it be one fat interface, several small ones, or replaced with a callback per kind of prompt?

The MCP elicitation handler is *already* a separate seam (`ElicitorFn`). We may end up with three or four orthogonal "prompter" hooks. Worth thinking about consolidating before they multiply.

### Should the agent loop itself be replaceable?

`agent.Agent.Run()` returns the ADK runner's iterator directly. That's fine when ADK is the runner, but if a consumer wants to wrap it (e.g. for retry, for compaction, for telemetry middleware), they have to wrap the iterator manually.

A `Middleware` pattern on `agent.New` would let consumers inject hooks ("before tool call", "after partial event"). Adds complexity; not yet worth it.

### When does the schema bump (`config.SchemaVersion = 1`)?

Any breaking change to `.agents/config.json` requires bumping `SchemaVersion`, which then forces every consumer's config to be migrated. We should be conservative — accumulate breaking changes into a single bump rather than dribbling them out.

The current schema feels well-shaped enough that we shouldn't need to bump for a while. If we add more provider-specific blocks (e.g. for Bedrock), they fit under `Model.Anthropic.Bedrock` or `Model.Bedrock` without breaking anything.

---

## How to update this document

When making a substantive architectural change:

1. Write the change in code with the rationale captured in commit message + (where appropriate) inline package comments.
2. Update this document's relevant section so future-you doesn't have to reconstruct the rationale from git history.
3. If a new section is warranted, add it in the order below and don't reshuffle existing sections — internal links to specific sections may exist elsewhere.

Honest design docs are unmaintained design docs that get burned and rewritten. Keep this one short and honest.
