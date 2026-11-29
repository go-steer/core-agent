---
title: Cost efficiency
---

What actually moves the cost needle on `core-agent` sessions, in rough order of impact. Built-in price tracking and per-model breakdowns make the tradeoffs measurable rather than guesswork; this page covers how to read those signals and the patterns that consistently reduce cost without sacrificing capability.

For the mechanism details see [Context management](/concepts/context-management/) and [Configuration → pricing](/reference/configuration/).

---

## The cost hierarchy

A rough sense of where dollars go on a typical coding session:

| Driver | Typical share of session cost | Lever |
|---|---|---|
| Input tokens (cumulative across turns) | 70-90% | Compaction, checkpoints, agentic wrappers |
| Output tokens | 10-25% | Tighter `AGENTS.md` ("be concise"), structured output formats |
| Per-turn model rate | Multiplier on both | Model selection (Pro vs Flash for subtasks) |
| Subtask + compaction LLM calls | 2-10% | Bounded by infrastructure, not operator-tunable |

**The input-token share is the killer.** Every turn re-sends the entire conversation history to the model. By turn 30, you're paying input-token prices for everything that came before, plus the new turn. The single biggest lever on cost is preventing that input-token total from growing without bound — which is exactly what compaction, checkpoints, and agentic wrappers do.

---

## Lever 1 — Model selection (biggest impact)

Frontier models (Gemini Pro, Claude Opus) cost up to 40x more per token than Flash/Haiku-tier models (Opus 5.5 is $4/$20 per MTok, Haiku 5.5 $0.10/$0.50). The "use Pro for everything" pattern is the most common source of accidentally expensive sessions.

### Pro+Flash split via agentic wrappers

The intended cost model for tool-heavy work: **parent on Pro/Opus for reasoning, subtasks on Flash/Haiku for content digestion.**

This now activates by default. `--agentic-tools` is on by default (since v2.1) and `--agentic-small-model` auto-defaults to the provider's cheap-tier model (`gemini-3.5-flash-lite` on Gemini/Vertex, `claude-haiku-5-5` on Anthropic) since v2.5. So with `--model claude-opus-5` (or any Pro/Opus parent), the split is in effect with no extra flags:

```bash
# v2.5+: default behavior — Pro/Opus parent, Flash/Haiku subtasks
core-agent --model claude-opus-5

# Explicit override is still supported (cross-provider, custom small model, etc.)
core-agent --model claude-opus-5 --agentic-small-model gemini-2.5-flash
```

Real numbers from a smoke session — single user prompt, `agentic_read_file` call:

```
Models:  gemini-3.1-pro-preview-customtools  (5 turns, 30822 in / 558 out, $0.0683)
       + gemini-2.5-flash                    (2 turns, 16520 in / 206 out, $0.0055)
```

- Pro: $0.0137/turn. Flash: $0.0028/turn. **~5x cheaper per turn.**
- Flash absorbed the heavy file content (16k input tokens) at a fraction of what Pro would have charged for the same read.

On a 50-turn session with 20 tool-heavy reads, the same workflow is projected at roughly $1.50 with the split vs $4.50 without. The savings compound on longer sessions because the parent's context stays smaller (lower input-token growth, higher cache-hit rate — see Lever 2 and [Measuring cost per passing task](#measuring-cost-per-passing-task) below).

### When NOT to split

- **Trivial tool calls.** A `read_file` on a 50-line file isn't worth a subtask hop; the overhead exceeds the savings. The agentic wrappers' descriptions account for this — the model only routes to them for "might be large" cases.
- **Precision-sensitive tool use.** Flash hallucinates on cross-corpus search ([issue #60](https://github.com/go-steer/core-agent/issues/60)). For `agentic_grep`-style workflows where citation accuracy matters, either use a more capable subtask model or spot-check results in the parent.
- **Single-model affinity.** If your `AGENTS.md` is tuned to a specific model's behavior, mixing models complicates the tuning. Test cross-model interactions before committing.

### Picking the parent model

If cost matters more than capability:

| Workload | Recommendation |
|---|---|
| Heavy code analysis, multi-step debugging | Pro / Opus |
| Lightweight Q&A, doc explanation, simple edits | Flash / Haiku as the parent (no split needed) |
| Long autonomous monitor that's mostly polling | Flash as parent, with `--ask=auto` |
| Mixed: code work + bulk reads | Pro parent + `--agentic-small-model=flash` |

The price-per-million-tokens delta between Pro and Flash is so large that the right answer is almost never "Pro everywhere." Look at `/stats` after a representative session and compare what you're actually using.

---

## Lever 2 — Context management (sustained impact)

The three context-management mechanisms (compaction, checkpoints, agentic wrappers) compound each other:

- **Agentic wrappers** prevent bloat from entering the parent's context in the first place. Less to compact later; less to send on every turn.
- **Checkpoints** carve the session into focused chunks at natural task boundaries. Each new task starts with a clean working set.
- **Compaction** catches the residual growth between boundaries. Reactive backstop.

### What each costs

| Mechanism | Cost per fire | Frequency | Net savings |
|---|---|---|---|
| Agentic wrapper subtask | $0.005-0.05 per call (Flash) | Per tool call | Replaces a $0.02-0.20 Pro read |
| Checkpoint summary | $0.01-0.05 (single LLM call on the parent model) | Per `/done` or `mark_task_done` | Slices ~10-50k tokens out of subsequent prompts |
| Compaction summary | $0.01-0.05 (same shape) | Auto: per 85% utilization trigger; Manual: per `/compact` | Slices history-to-date out of subsequent prompts |

All three were cost-instrumented in v2.0 ([fix #61](https://github.com/go-steer/core-agent/issues/61)) — the summarizer calls show up in `/stats` and `/context` so you can measure the actual overhead.

### When the savings pay off

**Compaction breaks even after ~5 additional turns past the boundary.** A 30k-token compaction summary that replaces 50k tokens of pre-summary history costs ~$0.05 to produce; the savings are ~$0.0033/turn on Pro thereafter. So 5+ post-summary turns and you're ahead.

**Checkpoints break even after ~3 turns of the next task.** Smaller win per fire than compaction, but you also avoid the model getting confused by stale context — quality dividend on top of the cost dividend.

**Agentic wrappers break even on every call** when the file is larger than ~500 lines. Smaller than that, the bare tool is cheaper.

### Disable when they wouldn't fire

For short headless one-shots (`core-agent -p "..."`) compaction and checkpoints would never fire — the session ends before either threshold is crossed. The flags `--no-compact` and `--checkpoint=off` skip the wiring entirely; saves a few KB of context budget that's otherwise spent on the auto-wired `mark_task_done` tool description.

Long-lived daemons want `--checkpoint=operator` instead: it drops the same tool description from every turn's prompt but keeps `/done` and the runtime heuristic, and it stops the model reaching for a completion report where an answer belonged. See [Context management → Choosing who declares a boundary](/concepts/context-management/).

### MCP digest wrap

MCP tool responses go through their own dedicated wrap layer (see [MCP reference → Structural digest wrap](/concepts/mcp/#structural-digest-wrap---no-mcp-digest)). The structural pruner ships default-on: JSON-shaped MCP responses get identifier-preserving compression before reaching the parent's context, and prose passthroughs are bounded at 64 KiB. This is the biggest cost lever for sessions that use MCP-heavy servers (GKE, GitHub, Linear, filesystem) — a 13-row `gke_list_clusters` table burns ~2k tokens raw and ~200 tokens digested, and MCP-heavy sessions typically hit that on every turn.

Since v2.9 the same wrap covers the survey-shaped built-ins — `read_many_files`, `grep`, `glob`, `list_dir` (see [Tools → Digested survey tools](/concepts/tools/#digested-survey-tools-v29)). On an uncached session that closes the largest remaining line item: a `read_many_files {pattern: "*"}` over a content root used to enter context at ~14k tokens and be resent on every turn after it, which in one measured GKE session was ~40% of the billed input.

The `--mcp-agentic-wrap-llm` opt-in adds a small-tier LLM subagent for responses the structural pruner can't reduce (prose, malformed JSON, JSON that's structurally minimal). Cost profile mirrors the `agentic_*` wrappers — subagent pays Flash/Haiku rates, parent-side savings run 90-95% of gross for typical GKE-shape responses. Enable via CLI or `mcp.json`.

The cumulative effect surfaces in `/context` under **Digest savings**:

```
Digest savings (vs. no-digest baseline):
  Structural: 12 calls, 41200 tokens saved (~$0.1442)
  Agentic:    3 calls, 22000 tokens saved (~$0.0769 net after $0.0002 subagent cost)
```

Labeled "vs. no-digest baseline" because these are hypothetical — what the session WOULD have cost without the wrap layer, not a reduction in real spend (real spend is `/stats`).

The agentic path's own subagent bill is real spend, and it lands on the session whose tool call triggered it: a turn on the subagent's model in that session's `/stats`, counting against that session's `--cost-ceiling`. So an idle-looking session can show small-tier turns it never prompted — those are its own MCP digests.

---

## Lever 3 — Prompt caching

Both Anthropic and Google support prompt caching: stable prefix content is hashed and a cached version reduces input-token billing for subsequent turns. The agent's system instruction + the early turns of a session are usually the cache hot path.

The two families get there differently, and both are **on by default**:

| Provider | Mechanism | Kill switch |
|---|---|---|
| `anthropic`, `anthropic-vertex` | `cache_control` breakpoints on the request: one on the system prefix, plus rolling markers over the conversation tail. No cache resource. | `--no-prompt-cache`, `model.anthropic.prompt_cache.enabled`, `--prompt-cache-ttl` / `model.anthropic.prompt_cache.ttl` (`5m` or `1h`) |
| `vertex` (Gemini) | An explicit `CachedContent` resource created after turn 1 and stamped onto later requests, on top of Vertex's opportunistic implicit cache. | `--no-context-cache`, `model.vertex.context_cache.enabled` |

The Anthropic side is what makes long sessions affordable on Claude: the runner replays the whole transcript every turn, so without breakpoints past the system block the transcript is re-billed at full rate on each turn and input cost grows quadratically with session length. Details and the invalidation rules are in [Providers → Prompt caching](/concepts/providers/#prompt-caching).

### What helps cache hits

- **Stable `AGENTS.md`.** Every word counts as cache material. Editing `AGENTS.md` mid-session invalidates the cache.
- **Consistent skill descriptions.** Same caveat — they're part of the system context the cache spans.
- **Compaction summaries land as `RoleUser`** which means they sit BEFORE the latest turn but AFTER the cached system prefix. The cache hit rate stays high because the prefix doesn't move; only the user/model turn pair changes.
- **`tools.disable`** for tools the agent doesn't need — reduces the system-prompt-side schemas, leaving more budget for cache-warm prefix.

### What hurts cache hits

- **Switching models mid-session** (e.g., `/model gemini-2.5-flash` after starting on Pro). The cache is per-model.
- **Adding/removing MCP servers via `/reload`.** Tool schemas change → cache invalidates.
- **`/compact`** triggers a model call that DOES warm the cache for the next turn. Just be aware: the compaction itself isn't cached (first time the model sees the summarization prompt + full history), but subsequent turns hit the post-summary cache cleanly. On Anthropic the summarizer call also declines to *write* an entry — its prefix is shared with nothing else, so the write premium would buy a read that never comes. Same for the checkpointer, `/btw`, and the two-turn subtasks behind the `agentic_*` wrappers.
- **A compaction or checkpoint rewrites the head of the history**, so on Anthropic the first turn after one is a full re-write of the message cache. Tools and system survive it.
- **Idling more than five minutes between single-call turns.** Anthropic entries live 5 minutes, so a lone conversational reply after a long pause writes a fresh entry (1.25x) and reads nothing. Turns that call tools are unaffected — their second request lands seconds later.
- **Fanning out more than ~26 parallel tool calls in one turn.** That appends more content blocks than the marker chain can reach back over, so the message cache misses for that turn and re-warms on the next.

### What's measurable

Since v2.7.0-dev.3 the `GET /sessions/<id>/usage` endpoint (which `/stats` renders) breaks input tokens into `input_tokens_cached` + `input_tokens_uncached` and reports both the actual `cost_usd` and a `cost_usd_uncached_reference` — the delta is the caching win. A `per_turn` array carries the same fields per model call so you can tell exactly which turns went cold and which warmed up. Curl it directly for scripting:

```console
$ curl -s http://<daemon>/sessions/<sid>/usage | jq '.overall'
{
  "input_tokens": 181449,
  "input_tokens_cached": 143937,
  "input_tokens_cache_write": 12000,
  "input_tokens_uncached": 25512,
  "output_tokens": 1405,
  "turns": 10,
  "cost_usd": 0.077,
  "cost_usd_uncached_reference": 0.284
}
```

The cached-vs-uncached rate split relies on `Pricing.CachedInputPerMTok` being set for your model. When it's not set, the daemon falls back to charging cached tokens at the full input rate — safer than silently pretending cached tokens are free, but it means `cost_usd_uncached_reference` will equal `cost_usd` even when `input_tokens_cached` is non-zero. Set your model's cache rate via `.agents/pricing.json` or `~/.core-agent/pricing.json` using the `cached_input_per_mtok` field. Rates vary by model — for example, `gemini-3.5-flash` charges 10% of input for cache reads (`$0.15/M`), older Gemini families used 25%.

**Served-model pricing.** Every billing site — live turns, subtasks, subagents, internal calls, the auto-mode approver, and eventlog replay — prices a call on the provider response's echoed `ModelVersion` first on that call's billing backend, falling back to the requested model name when the echo is empty or uncatalogued (such as a Vertex endpoint resource path) ([#1548](https://github.com/go-steer/core-agent/issues/1548)). When a provider serves a different priced model than requested, the billed model is recorded in `per_model`, `per_turn`, and the durable spend ledger, and `/usage` annotates the turn with `(requested <model>)` alongside `requested_model` in the JSON payload.

**Cache writes are a third bucket, not a discount.** Anthropic bills the tokens that *establish* a cache entry at a premium — 1.25× the base input rate on the 5-minute TTL, 2× on the 1-hour one — and reports them separately from cache reads. `input_tokens`, `input_tokens_cached` (reads), and `input_tokens_cache_write` are disjoint: uncached is the remainder after subtracting both. Before v2.9 written tokens fell into the uncached remainder and were billed at 1×, understating every cache-warming turn by the premium ([#263](https://github.com/go-steer/core-agent/issues/263)). The write rate lives in the same pricing files under `cache_creation_input_per_mtok`; it ships populated in the builtin table for every Claude model, and an unset rate degrades to the base input rate (the old understated number) rather than to free. Gemini/Vertex don't bill writes per token — they bill cache *storage* per hour — so their rows leave it unset and the wire field is omitted.

### The important caveat: implicit caching is opportunistic

Vertex implicit caching (the default-on prefix cache on Gemini) is designed for short-term optimization and offers **no guarantees**. From Google's docs:

> Cache hits are more likely when you place large, unchanging content at the beginning of your prompts and send similar requests in close succession. The cache likely relies on in-memory systems and its contents can be evicted based on system load, memory pressure, and time since last access. There is no settable or queryable TTL. Benefits are not guaranteed, unlike explicit caching.

Practical consequence: `input_tokens_cached` on `/usage` reports **what Vertex chose to cache post-hoc**, not a savings floor you can plan around. Two turns of an identical prompt shape within seconds usually hit the cache; the same two turns 10 minutes apart may not. The `cost_usd_uncached_reference` delta is honest as a "here's what today's turn saved" number — treat it as informational, not as forecasted ROI.

This caveat is Gemini-specific. Anthropic prompt caching is explicit in both directions: core-agent asks for the entry with a `cache_control` marker, and the response reports exactly what was read and what was written. There is no opportunistic layer to reason about — a read either hits the marked prefix or it doesn't.

For **deterministic** cache savings on Vertex, core-agent ships [explicit context caching](https://cloud.google.com/vertex-ai/generative-ai/docs/context-cache/context-cache-overview) — a `CachedContent` resource with a settable TTL, created after turn 1 and referenced by later requests ([#221](https://github.com/go-steer/core-agent/issues/221)). It is on by default; see [Providers → Context caching](/concepts/providers/#context-caching).

---

## Lever 4 — Output token shape

Output tokens are usually 10-25% of total cost, but they're 4-6x more expensive per-token than input on most models. Tightening output is the cheap fix when the model is being unnecessarily verbose.

### Thinking tokens are output you don't see

Thinking models bill their reasoning at the output rate, and it can dwarf the visible answer — one measured agentic Gemini turn spent 6,449 thinking tokens. core-agent prices it into every cost figure and ceiling, but how it *shows* depends on the provider:

- **Gemini / Vertex Gemini** report thinking separately from output. A `-p` run's closing summary names it after the model, so the dollar figure is explained rather than looking high for the arrows beside it:

  ```
  core-agent: 2 turn(s) · ↑2000 ↓100 tokens · $0.0093 (gemini-3.5-flash) · +600 thinking tokens (billed as output)
  ```

  `↓` stays the visible output alone. The same count appears as `thoughts` in `/usage` and as the `thoughts` token type in [metrics](/concepts/metrics/).
- **Anthropic** bills thinking inside `output_tokens` and reports no separate count, so it is already in `↓` and the summary adds nothing for those turns. If an Anthropic parent sends its `agentic_*` subtasks or digest summarizer to a Gemini model, *their* thinking does appear in the segment — it is real spend that `↓` doesn't contain.

### `AGENTS.md` patterns that reduce output

```markdown
## Output style

- Default to concise. Plain prose, no bullet lists unless explicitly asked.
- Cite file:line; don't paste more than 10 lines verbatim unless asked.
- One-paragraph explanations for "how does X work" questions. Expand on request.
- Skip social niceties ("Sure, here's...", "I hope this helps!").
```

### Structured output formats

If your workflow produces predictable output (a review, a checklist, a status report), specify the format:

```markdown
Output a structured review with these three sections:

✅ Things done well (1-2 lines each, max 5)
⚠️ Issues to fix before merging (file:line + suggested change)
💡 Optional improvements (separate section, don't block on these)
```

The model defaults to natural-language verbosity; a fixed format clips it down.

### Avoid open-ended "explain X" requests

"Explain how authentication works" produces ~500 output tokens. "What file handles authentication and which function is the entry point?" produces ~50. Both are useful queries; the latter is 10x cheaper.

---

## Reading `/context` for cost decisions

`/context` is the operator surface for "where's my budget going":

```text
Context-management activity:
  Compactions:  1 (last 4m12s ago, focus: auth module)
  Checkpoints:  3 (last 51s ago, note: finished surveying messageKinds)
  Summarized:   8420 chars across all boundaries
  Subtasks:     2 (32919 in / 338 out tokens, $0.0107 rolled up to /stats total)
  Models:       gemini-3.1-pro-preview-customtools (5 turns, 30822 in / 558 out, $0.0683)
              + gemini-2.5-flash (2 turns, 16520 in / 206 out, $0.0055)
```

**Things to look for:**

- **Models row shows the Pro+Flash split is working** if Flash has a meaningful turn share. If Flash is 0 turns but you passed `--agentic-tools`, the model isn't routing through the wrappers — strengthen the `AGENTS.md` framing (see [Subagents and wrappers](/agent-design/subagents-and-wrappers/)).
- **Subtasks row vs. Models row Flash entry should match** — both come from the same accounting; they're cross-checks on each other.
- **Compactions count vs. session length:** if you've been running for an hour with no compactions, either your context isn't large enough to need one (good) or compaction isn't wired (`--no-compact` was passed).
- **Summarized chars total** tells you how much history-collapse is in play. Low number on a long session = either no compactions or no checkpoints fired.

---

## Common cost mistakes

| Mistake | What it costs | Fix |
|---|---|---|
| Default model is Pro/Opus, no `--agentic-small-model` | 30-50% over-spend on tool-heavy work | `--agentic-tools --agentic-small-model gemini-3.5-flash-lite` |
| Long `AGENTS.md` repeating default instruction guidance | 5-10% over-spend across all turns + worse model attention | Strip rules covered by `agent.DefaultInstruction` |
| Tools enabled the agent never uses | 2-5% over-spend on every turn (schema in prompt) | `tools.disable` the unused ones |
| Switching models mid-session | Cache invalidation, ~10-30% input-token over-spend per turn after switch | Pin the model in `config.json`; switch only when intentional |
| Output verbose by default | 5-15% over-spend on outputs | `AGENTS.md` rule: "default to concise" |
| Disabling compaction "just in case" | Long sessions hit context wall ($BIG cost or session death) | Leave compaction on; disable only for known-short runs |
| Re-reading files the agent already digested via agentic_* | Pro-priced redundant reads | `AGENTS.md` rule: "trust digests; don't verify with bare read_file" |

---

## A rough decision tree

**"My session is more expensive than I expected."** Run `/context`. Check:

1. Is the Models row showing Flash? If not, the wrappers aren't being used → fix the prompt or restart with `--agentic-tools`.
2. Is the Compactions count zero on a long session? Either the session isn't large enough (probably fine) or you have `--no-compact` somewhere (fix the config).
3. Is the per-turn input growing without bound? Use `/compact` manually; consider whether a `/done` boundary is appropriate.

**"I'm starting a new project and want to minimize cost from day 1."**

1. Pin a model in `config.json` — don't rely on auto-detection
2. Default to `Pro+Flash split`: `--agentic-tools --agentic-small-model gemini-3.5-flash-lite` (or `claude-haiku-5-5` on Anthropic)
3. Write a concise `AGENTS.md` with an output-style section ("default to concise")
4. Leave compaction + checkpoints on (default-on)
5. Disable tools the agent doesn't need with `tools.disable`

**"I'm running an autonomous long-running monitor."**

1. Parent on Flash, not Pro — monitors don't need frontier reasoning
2. Tight budgets: `WithMaxCost`, `WithMaxWallclock`, `WithPerTurnTimeout`
3. `--ask=auto` so the agent can refuse cleanly when it would otherwise block on a prompt
4. Read-only tool surface where possible (`tools.disable` + permission allow patterns)
5. Skip `--agentic-tools` — monitors do small reads, not bulk content digestion. The wrapper overhead doesn't pay off.

---

## Measuring cost per passing task

Headline claims that combining model-tier splitting, structural/agentic digests, and prompt caching cuts multi-turn session spend by **5–10×** should be read with an explicit qualification: until you run the task suite against your own live workload, that range is a **projection from per-token list prices and modeled multi-turn prompt growth**, not a universal end-to-end guarantee.

What matters in production is **cost per passing task** (`TotalCostUSD / TasksPassed`), not cost per token or cost per turn. A configuration that cuts per-turn token spend in half by aggressive summarization but causes 30% of tasks to fail or retry is more expensive per completed task than a conservative baseline.

`core-agent` checks in a reproducible four-configuration benchmark harness in `internal/evals/costbench` (`go test -v ./internal/evals/costbench/...`) that prices a 5-task multi-turn engineering/operations suite through `pkg/pricing` (`usage.PriceOnCatalog` + `CostUSDForTurn`, including Anthropic's 1.25× 5-minute cache-write premium) and grades task completion:

| Configuration | Description | Anthropic (`claude-opus-4-6` + `claude-haiku-4-5`) cost / passing task | Gemini (`gemini-2.5-pro` + `gemini-2.5-flash`) cost / passing task |
|---|---|---:|---:|
| `single_uncached` | Single frontier reasoning model, prompt caching off | $4.7480 (1.00×) | $1.2026 (1.00×) |
| `single_cached` | Single frontier reasoning model, prompt caching on | $1.1195 (4.24×) | $0.2656 (4.53×) |
| `split_uncached` | Frontier parent + small-tier subtask digestion, prompt caching off | $1.6504 (2.88×) | $0.4335 (2.77×) |
| `split_cached` | Frontier parent + small-tier subtask digestion + prompt caching on | $0.5097 (9.31×) | $0.1387 (8.67×) |

Use `costbench.RunSuite` with a live `TaskExecutor` to measure your own task set across all four configurations before quoting savings for a specific deployment.

---

## Where to go next

- **[Context management](/concepts/context-management/)** — the underlying mechanisms; library API for `WithCompactor` / `WithCheckpointer`
- **[Subagents and wrappers](/agent-design/subagents-and-wrappers/)** — design patterns for `agentic_*` + background subagents
- **[System instructions](/agent-design/system-instructions/)** — `AGENTS.md` patterns including output-style rules
- **[Configuration → pricing](/reference/configuration/)** — `pricing.refresh`, `pricing.source`, per-model override; the layered catalog
- **[Providers](/concepts/providers/)** — model IDs, per-backend pricing notes
