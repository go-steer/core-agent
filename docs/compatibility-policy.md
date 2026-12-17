# Public API Compatibility & Deprecation Policy

**Status:** shipped — Settled ([#1368](https://github.com/go-steer/core-agent/issues/1368), [#1373](https://github.com/go-steer/core-agent/issues/1373), [#1398](https://github.com/go-steer/core-agent/issues/1398))

This document defines which packages in `github.com/go-steer/core-agent/v3` carry a Semantic Versioning compatibility promise, how CI enforces that promise on every pull request, and how deprecated symbols are tracked to removal.

## Settled decisions (do not relitigate)

1. **The promised surface is an explicit subset of `pkg/`, recorded in [`dev/api-surface.txt`](../dev/api-surface.txt).** Exporting a package under `pkg/` so that `cmd/`, `internal/`, or sibling repositories can share wiring does not automatically place it under the SemVer guarantee. Every importable library package in `pkg/` is classified in `dev/api-surface.txt` as either `promised` or `unsupported`.
2. **`TestEveryImportablePackageIsADecision` gates new packages.** Adding a new importable package under `pkg/` without classifying it in `dev/api-surface.txt` fails `go test ./internal/testutil`.
3. **`dev/tools/verify-apidiff` gates incompatible changes to `promised` packages.** On every PR, CI compares each `promised` package against the nearest GA release tag (`v[1-9]*`, excluding `*-*` pre-releases) using `golang.org/x/exp/cmd/apidiff`.
4. **Every `Deprecated:` doc comment in `pkg/` ends with `Removed in v<N>.<M>.`.** `TestDeprecationMarkersNameTheirRemoval` in `internal/testutil/deprecation_test.go` parses every non-test Go file under `pkg/` and fails on any `Deprecated:` paragraph without a concrete removal version.
5. **Exposed `unsupported` types in `promised` APIs inherit the `promised` SemVer guarantee ([#1687](https://github.com/go-steer/core-agent/issues/1687)).** When a `promised` package exposes a type from an `unsupported` package in its exported signatures, struct fields, or type aliases, that exposed type and its exported surface are governed by the `promised` SemVer contract for the remainder of the major series. Unexposed symbols in the same `unsupported` package remain `unsupported`. New `promised` → `unsupported` imports are blocked by `TestCrossBoundaryEdgeRatchet` (`dev/cross-boundary-edges.txt`).

## Out of scope

- Moving `unsupported` packages under `internal/` before v4.0 when external sibling modules (`go-steer/cogo`, `extras/`) still import them.
- Enforcing `apidiff` on `cmd/`, `internal/`, `dev/`, `examples/`, `extras/` (such as `extras/scion`, which is a separate Go module), or `unsupported` packages in `dev/api-surface.txt`.

---

## 1. Promised vs. unsupported packages (`dev/api-surface.txt`)

[`dev/api-surface.txt`](../dev/api-surface.txt) partitions `pkg/` into two dispositions:

### `promised` packages (SemVer-governed)

The 27 `promised` packages form the supported embedding API of `core-agent`:

- `pkg/agent`, `pkg/agent/autonomous`, `pkg/agent/background`
- `pkg/approver`
- `pkg/attach/wire`
- `pkg/config`
- `pkg/evals`, `pkg/evals/judge`
- `pkg/eventlog`
- `pkg/instruction`
- `pkg/mcp`
- `pkg/memory`
- `pkg/models`, `pkg/models/anthropic`, `pkg/models/gemini`, `pkg/models/mock`, `pkg/models/profiles`
- `pkg/permissions`
- `pkg/pricing`
- `pkg/recording`
- `pkg/runner`
- `pkg/skills`
- `pkg/telemetry`
- `pkg/tools`
- `pkg/transcript`
- `pkg/usage`
- `pkg/watchdog`

Within a major series (`v3.x`), exported types, functions, methods, constants, and variables in `promised` packages do not change incompatibly in minor (`v3.X.0`) or patch (`v3.X.Y`) releases. Additive changes (new exported symbols, new optional struct fields, new functional options) ship in minor releases; bug fixes that preserve signatures ship in patch releases.

### `unsupported` packages (composition-only)

Packages marked `unsupported` in `dev/api-surface.txt` live under `pkg/` so `cmd/core-agent`, `cmd/core-agent-tui`, `examples/`, and sibling binaries can share daemon/CLI wiring, wire protocols, or internal routing tables without duplicating code:

- `pkg/agentenv` — daemon and sandbox environment readers (`CORE_AGENT_*`)
- `pkg/approval` — durable write gate and operator approval plugin (`#1400`)
- `pkg/attach` — HTTP/SSE remote-attach server and handler (re-exports `pkg/attach/wire` by alias)
- `pkg/attachadapter` — bridge adapting `pkg/agent` onto `pkg/attach`
- `pkg/auth` — static bearer-token authentication (moving to `go-steer/purser`)
- `pkg/childenv` — child-process credential-stripping helper
- `pkg/compose` — CLI/daemon composition glue lifted out of `cmd/core-agent`
- `pkg/digest` — local digesting primitives backing `pkg/tools/agentic`
- `pkg/statestore`, `pkg/statestore/agentengine`, `pkg/statestore/conformance`, `pkg/statestore/memory` — pluggable session-state backends and their conformance suite (`docs/external-state-design.md`); the `Transcript` seam itself is in `pkg/eventlog`
- `pkg/hooks` — lifecycle hook runner
- `pkg/memory/memorybank` — Vertex AI Agent Engine Memory Bank backend for `pkg/memory` (`#948`)
- `pkg/memory/memtest` — shared conformance suite for `pkg/memory.Backend` implementations
- `pkg/memory/memtools` — model-facing `recall_memory` / `persist_memory` / `forget_memory` tools over a `pkg/memory.Router`
- `pkg/memory/sqlfts` — pure-Go SQLite FTS5 backend for `pkg/memory` (`#948`)
- `pkg/modeltier` — model-tier routing table
- `pkg/session` — deprecated forwarding alias for `pkg/transcript` (removed in v4.0)
- `pkg/taskclass` — task-classification heuristics
- `pkg/tools/agentic` — agentic-MCP wrapper toolset
- `pkg/tools/alert` — outbound webhook `alert` tool implementation
- `pkg/tools/peer` — peer-session messaging tools
- `pkg/tools/vcs` — built-in `vcs_*` GitOps tool suite over `go-steer/core-vcs` (`#1490`)

`unsupported` packages may change signatures between minor releases without a major version bump, with one exception: a type that a `promised` package exposes in its exported API is covered by the `promised` guarantee, as the next section defines.

### When a `promised` package exposes an `unsupported` type ([#1687](https://github.com/go-steer/core-agent/issues/1687))

External consumers (such as `kube-agents`) that import only `promised` packages must be able to rely on SemVer without tracking internal package classifications. Accordingly:

- **The `promised` contract wins for reachable types.** Any `unsupported` type referenced in a `promised` package's exported function/method signatures, struct fields, interface methods, or exported type aliases inherits the `promised` SemVer guarantee for the remainder of the major series (`v3.x`). Its exported fields, methods, and signatures cannot change incompatibly in minor or patch releases without a breaking-change acknowledgement. Note that `dev/tools/verify-apidiff` runs in single-package mode on `promised` packages only — it catches changes to a `promised` package's own references to those types, while field and method stability inside the referenced `unsupported` types is enforced by policy and code review (since running `apidiff` on `unsupported` packages is out of scope).
- **Unexposed symbols in that `unsupported` package remain `unsupported`.** Symbols in the `unsupported` package that are not reachable from any `promised` package's exported API remain composition-only and may still change between minor releases.
- **New import edges are gated; new exposures through an existing edge are not.** `TestCrossBoundaryEdgeRatchet` (`internal/testutil/imports_test.go`) freezes the `promised` → `unsupported` package-pair imports in [`dev/cross-boundary-edges.txt`](../dev/cross-boundary-edges.txt), so a new edge needs a stated reason. It does not look at signatures: a new exported exposure through an already-listed edge passes the test and is caught only in review. Existing API exposures are marked `debt` to be promoted to `promised` or decoupled before `v4.0`. The table lists the types each `promised` API names directly; types reachable through them (their field and method types) are covered by the same rule and are not enumerated here:

| `promised` package | Exported symbol(s) | Exposed `unsupported` type(s) |
|---|---|---|
| `pkg/agent` | `(*Agent).InjectAs`, `InjectAsContext`, `InjectAsContextWithID`, `QueueAsContext`, `QueueAsContextWithID`, `ResumeWith`, `ResumeWithContext` | `pkg/auth.Caller` |
| `pkg/agent/autonomous` | `(*Handle).InjectAs` | `pkg/auth.Caller` |
| `pkg/config` | `Config.Hooks` | `pkg/hooks.Config` |
| `pkg/evals` | `ProposedChange` (type alias) | `pkg/approval.ProposedChange` |
| `pkg/eventlog` | `(*DecisionStore).RecordDecision`, `ListDecisions`; `(*Handle).RecordDecision`, `SessionDecisions` | `pkg/approval.Decision` |
| `pkg/mcp` | `DigestOptions.Store`, `DigestOptions.OnResult` | `pkg/digest.Store`, `*pkg/digest.Result` |
| `pkg/tools` | `DigestOptions.Store`, `DigestOptions.OnResult`; `RetrieveRawOptions.Store` | `pkg/digest.Store`, `*pkg/digest.Result` |

---

## 2. Automated API diff check (`dev/tools/verify-apidiff`)

`dev/tools/verify-apidiff` (and its CI delegator `dev/ci/presubmits/verify-apidiff`) runs `golang.org/x/exp/cmd/apidiff` against the nearest GA release tag reachable from `HEAD` (`git describe --tags --abbrev=0 --match 'v[1-9]*' --exclude '*-*'`).

For every `promised` package in `dev/api-surface.txt` that existed at the baseline tag:

1. An API snapshot of the baseline tag is exported from `git archive <base-tag>`.
2. `apidiff` compares the baseline snapshot against the current working tree.
3. Any line under `Incompatible changes:` fails the presubmit unless it is explicitly acknowledged in either:
   - [`dev/api-breaks.txt`](../dev/api-breaks.txt) (`<package> <symbol> # <issue-or-reason>`), or
   - a `changelog.d/<issue>[-<slug>].breaking.md` fragment (or a pre-release section since `<base-tag>` in [`CHANGELOG.md`](../CHANGELOG.md)) carrying a `- **BREAKING:** ` bullet whose line names **both** the package (`` `pkg/foo` `` or `` `foo` ``) **and** the symbol (`` `Bar` ``, `` `Type.Method` `` or `` `foo.Bar` ``) in backticks. One bullet acknowledges the breaks it names, not every later break in that package.

`dev/release/cut-ga-tag.sh` refuses to cut a non-major GA release (`vX.Y.Z` where `Y != 0` or `Z != 0`) while `dev/api-breaks.txt` has active entries, `changelog.d/` contains a `.breaking.md` fragment, or any folded pre-release section in `CHANGELOG.md` contains a `**BREAKING:**` bullet. When preparing a `/vN` module-path rename before the first `vN.0.0` GA tag (where `apidiff` sees every cross-package type's import path change from `/v(N-1)` to `/vN`), record `pkg/<name> * # vN module path rename` in `dev/api-breaks.txt` (or override `APIDIFF_BASE_TAG` once `vN.0.0-dev.1` is tagged) and clear `dev/api-breaks.txt` when cutting `vN.0.0`.

---

## 3. Deprecation policy & the v4.0 removal schedule (`#1373`)

When a symbol or package in `pkg/` is superseded:

1. Keep the old symbol working as a thin forwarder or alias for the remainder of the current major series.
2. Add a Go doc comment paragraph starting with `Deprecated:` that names the replacement and ends with `Removed in v<N>.<M>.` (for example, `// Deprecated: use Foo instead. Removed in v4.0.`).
3. `internal/testutil.TestDeprecationMarkersNameTheirRemoval` enforces that every `Deprecated:` marker in `pkg/` ends with a concrete `Removed in v<N>.<M>.` sentence.

### Symbols scheduled for removal in v4.0

| Package | Deprecated symbol(s) | Replacement | Removal target |
|---------|----------------------|-------------|----------------|
| `pkg/agent` | `DefaultInstruction`, `WithSystemInstructionPrefix` | `WithMode`, `WithExtraInstruction`, `WithUserInstruction` | `v4.0` |
| `pkg/agent` | `(*Agent).SetAttachEmitter` | `(*Agent).SetOperatorEventEmitter` | `v4.0` |
| `pkg/agent/autonomous` | `AutonomousHandle`, `AutonomousOption`, `RunAutonomous`, `StartAutonomous`, `ResumeAutonomous` | `Handle`, `Option`, `Run`, `Start`, `Resume` | `v4.0` |
| `pkg/attach` | `EmitTarget` | `OperatorEventTarget` | `v4.0` |
| `pkg/attachadapter` | `(*Adapter).SetAttachEmitter` | `(*Adapter).SetOperatorEventEmitter` | `v4.0` |
| `pkg/compose` | `ConfigGrantStore`, `AppendPathScopeEntry` | `permissions.ConfigGrantStore`, `permissions.AppendPathScopeEntry` | `v4.0` |
| `pkg/compose` | `AppendPathScope`, `AppendPermissionsAllow`, `AppendPermissionsDeny`, `AppendBuiltinAllowExtra`, `PersistModelChoice`, `PersistThemeChoice` | `config.AppendPathScope`, `config.AppendPermissionsAllow`, `config.AppendPermissionsDeny`, `config.AppendBuiltinAllowExtra`, `config.PersistModelChoice`, `config.PersistThemeChoice` | `v4.0` |
| `pkg/config` | `PermissionsConfig.RequirePlanArtifact` | `PermissionsConfig.PlanMode` (read via `ResolvedPlanMode`) | `v4.0` |
| `pkg/models/anthropic` | `WithCacheSystem` | `WithPromptCache` | `v4.0` |
| `pkg/models/gemini` | `GroundingProjection` | `github.com/go-steer/core-models/adkv2.GroundingProjection` | `v4.0` |
| `pkg/runner` | `REPL`, `REPLWithInitialPrompt`, `REPLWithAgent`, `REPLWithAgentAndInitialPrompt` | `runner.Run(ctx, runner.RunOptions{...})` | `v4.0` |
| `pkg/session` | Entire package (`SchemaVersion`, `SessionsDirName`, `Transcript`, `Message`, `Usage`, `ErrNoProject`, `Save`) | `pkg/transcript` | `v4.0` |

### Overlapping entry-point families tracked for v4.0 consolidation

In addition to the 33 deprecated symbols above (including `pkg/runner.REPL*`, which already forward to `runner.Run(ctx, runner.RunOptions{...})`), two multi-method entry-point families on `pkg/agent.Agent` are tracked under [#1373](https://github.com/go-steer/core-agent/issues/1373) for option-struct consolidation before `v4.0`:

- **Message injection (`Agent.Inject`, `Agent.InjectAs`, `Agent.InjectAsContext`, `Agent.InjectAsContextWithID`, `Agent.QueueAsContext`, `Agent.QueueAsContextWithID`)**: six methods differing on caller attribution, context cancellation, prompt-ID return, and immediate-wake vs. queue-only delivery.
- **Operator-hold resumption (`Agent.Resume`, `Agent.ResumeWithMode`, `Agent.ResumeWith`, `Agent.ResumeWithContext`)**: four methods differing on whether a resume mode (`steer` / `continue` / `abandon`), an atomic steering message + caller identity, and request context are supplied when releasing the pause gate.
