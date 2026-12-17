# Reassessing `mast-web` Packaging in `core-agent`

**Status:** proposed (reassessment triggered during TUI/Web sync after `mast-web` PR #157)

## TL;DR

**Stop embedding `mast-web` into `core-agent` binaries and container images (Option A).**

Embedding `mast-web` via `//go:embed` + `.mast-web-version` + `dev/tools/fetch-mast-web` was designed when `mast-web` was a static SPA tarball and `core-agent` had no default listener auth. Today:

1. **`core-agent --ui` is deadlocked by its own default security posture.** `pkg/attach/server.go` mounts `/ui/*` behind `Auth.Middleware`, while `#1201`/`#1266` requires a bearer token whenever `bash` is enabled (the default). A browser navigating to `http://localhost:7777/ui/` gets `401 Unauthorized` before `index.html` or the token modal can ever load.
2. **`mast-web` has outgrown static embedding.** `ghcr.io/go-steer/mast-web` (~10 MB distroless multi-arch image) ships `mast-web-server`, which provides same-origin reverse proxying (`BACKEND_URL`), server-side credential injection (`BACKEND_TOKEN`, `google-oauth`, `google-id-token`), IAP/OIDC edge auth (`AUTH_MODE`, `X-Asserted-Caller`), and SSE lifetime caps — capabilities an embedded static SPA cannot offer.
3. **The embed creates ongoing build, supply-chain, and release-train friction for a path nobody smoke-tests.** `go install` and local `go build` ship an empty placeholder that fails at runtime; release builds download tarballs and `.sha256` sidecars from the same remote URL (TOFU, no pinned digest); `core-agent-slim` (`-tags no_tui`) still embeds `mast-web`; `Dockerfile` and `dev/tools/save-licenses` carry bespoke license plumbing; and `.mast-web-version` sat blank for 5 months (Jun–Nov 2026) and is already behind `mast-web` `main` (PR #157, attach protocol v1.21–v1.22).

**Recommendation:** Adopt **Option A** — remove the embedded bundle (`.mast-web-version`, `dev/tools/fetch-mast-web`, `internal/webui/`, release-pipeline hooks, and bespoke license plumbing), deprecate `--ui` with a clear migration pointer to `ghcr.io/go-steer/mast-web` (removing the flag in `v4.0`), and keep `--ui-dir` / `attach.Options.UI` as a minimal local-dev / embedder mount (fixing `/ui/*` auth bypass and adding a `dev/smoke/` test). If the team prefers zero static-file serving on the attach listener, **Option C** removes `--ui-dir` and `attach.Options.UI` as well.

---

## Evidence from the codebase

Binary size is **not** the primary problem: `mast-web-v0.7.0.tar.gz` is 355 KB compressed (~1.5 MB uncompressed across 82 files). The real cost is broken runtime behavior, architectural mismatch, and release coupling:

| Area | Verified state in `core-agent` | Impact |
|---|---|---|
| **Auth deadlock on `/ui/`** | `pkg/attach/server.go` registers `/ui` and `/ui/*` on `s.mux`, which is wrapped by `s.opts.Auth.Middleware(handler)`. Only `/healthz` and `/.well-known/agent-card.json` are in `s.public`. | Following the Quickstart in `docs/site/src/content/docs/reference/web-ui.md` (`--attach-token-file ... --ui`, then `open http://localhost:7777/ui/`) returns `401 Unauthorized` because browsers do not send `Authorization: Bearer` on page navigation. |
| **Broken Quickstart endpoint advice** | `docs/site/src/content/docs/reference/web-ui.md` tells operators they can enter `/attach` as the relative backend endpoint. | `core-agent` serves attach routes at `/` (`/sessions`, `/capabilities`, `/status`), not `/attach`. `/attach` is `mast-web-server`'s `API_PREFIX` reverse-proxy prefix. |
| **Zero smoke coverage** | `dev/smoke/` has no test exercising `--ui` or `--ui-dir`. | Both the 401 deadlock and a 5-month blank `.mast-web-version` (`#346`/`#348`) shipped unnoticed. |
| **`go install` / `go build` brokenness** | `internal/webui/dist/` is gitignored with only `.gitkeep` tracked. | Every `go install github.com/go-steer/core-agent/v3/cmd/core-agent@latest` and local `go build ./cmd/core-agent` produces a binary whose `--ui` flag fails at runtime (`embedded mast-web bundle is empty`). |
| **Supply-chain & reproducibility** | `.goreleaser.yml` and `.github/workflows/release-images.yml` run `./dev/tools/fetch-mast-web` during release builds, fetching both `mast-web-<tag>.tar.gz` and `.sha256` from the same GitHub Release URL. | Trust-on-first-use (no SHA-256 pinned in `.mast-web-version`); release builds depend on live external downloads outside Go's `go.sum` verification. |
| **Bespoke license plumbing** | `Dockerfile` and `dev/tools/save-licenses` both special-case `internal/webui/dist/vendor/THIRD_PARTY_LICENSES.txt` (`#1667`). | Non-Go asset notices must be maintained in parallel with `go-licenses`. |
| **Leaks into `core-agent-slim`** | `.github/workflows/release-images.yml` runs `fetch-mast-web` whenever `matrix.variant == 'core-agent'`, which includes `core-agent-slim` (`-tags no_tui`). | The headless slim image built to strip UI dead weight still embeds `mast-web` because there is no `no_ui` build tag. |
| **Release-train version skew** | `.mast-web-version` was blank Jun–Nov 2026 (introduced `a2218eac`, pinned `e21aa8b6`), pinned to `v0.7.0` in `#1576`, and is already behind `mast-web` `main` (PR #157 adds protocol v1.21–v1.22 and `core-tui` v0.32 parity). | Every `mast-web` fix requires a `mast-web` tag, a `core-agent` pin-bump PR, and a `core-agent` release to reach `--ui` users. |
| **Product-surface overlap** | Per `docs/north-star.md`, Goal 2 (local developer CLI) is `core-agent` + `core-tui` + `builtin:coder`; `mast-web` targets remote/cluster operators. | Local developers already have an embedded TUI (`core-tui`) and `core-agent-tui`. Cluster/remote operators need `mast-web-server`'s BFF auth and reverse proxy anyway. |

---

## Options & trade-offs

| Dimension | Option A (Recommended): Retire embedded bundle; keep `--ui-dir` | Option B: Keep embedding, fix runtime & build | Option C: Retire `--ui` and `--ui-dir` completely |
|---|---|---|---|
| **Single-binary `--ui`** | Deprecated in `v3.x` (actionable error pointing to `ghcr.io/go-steer/mast-web` / `--ui-dir`); removed in `v4.0`. | Works in release binaries/images only (still fails in `go install`). | Deprecated in `v3.x`, removed in `v4.0`. |
| **Attach listener auth** | Dedicated read-only (`GET`/`HEAD` only) `/ui` + `/ui/` prefix bypass ahead of `Auth.Middleware` (inside `loopbackHostGuard`, with strict path canonicalization; API routes remain auth-gated) so `--ui-dir` works with `--attach-token`. Relaxes `publicBypass`'s exact-path-only invariant (`pkg/attach/server.go:651-654`). | Same: `/ui/*` must bypass `Auth.Middleware`, weakening the "single auth boundary" claim and `publicBypass`'s exact-path-only invariant, and browser still holds bearer token in `localStorage`. | Zero public UI bypass on the attach listener; preserves `publicBypass`'s exact-path-only invariant and keeps the attach server API-only. |
| **Release & supply chain** | Eliminates `fetch-mast-web`, `.mast-web-version`, `internal/webui/`, and bespoke `#1667` license rules from `Dockerfile`, `.goreleaser.yml`, `release-images.yml`, and `save-licenses`. | Must pin SHA-256 in `.mast-web-version`, add `no_ui` build tag for `core-agent-slim`, keep bespoke license plumbing, and maintain bump cadence. | Same cleanup as Option A, plus removes `pkg/attach/handlers_ui.go` and `attach.Options.UI`. |
| **Local `mast-web` dev** | `--ui-dir ~/projects/mast-web/dist` continues to work (with smoke test). | Works. | Developers use `mast-web`'s `make dev` or `mast-web-server` with `BACKEND_URL` (already supported). |
| **Go API surface (`dev/api-surface.txt`)** | `pkg/attach` is `unsupported`; keeping `Options.UI` is non-breaking. | Non-breaking. | `pkg/attach` is `unsupported`, so removing `Options.UI` is allowed, though slightly more churn for embedders. |

**Why Option A over Option B:** Fixing Option B requires weakening the attach listener's auth boundary for `/ui/*`, maintaining pinned SHA-256 digests and `no_ui` build tags, keeping bespoke non-Go license collection, and still shipping a `go install` binary whose `--ui` fails — all to deliver a degraded version of `mast-web` without BFF auth or server-side token injection. `ghcr.io/go-steer/mast-web` already solves the operator web UI deployment cleanly and decouples release cadences.

**Why Option A over Option C (with Option C noted as a valid alternative):** Retaining `--ui-dir` and `attach.Options.UI` (~50 lines in `pkg/attach/handlers_ui.go`) preserves a zero-dependency escape hatch for custom embedders and local static-bundle testing at negligible maintenance cost. However, if the team wants to preserve `publicBypass`'s exact-path-only security invariant (`pkg/attach/server.go:651-654`) and keep the attach listener strictly API-only with no public `/ui/*` prefix bypass, Option C is the cleaner alternative.

---

## Proposed implementation plan (Option A)

### Retire embedded `mast-web` bundle and release fetch {#WUI-1}

- Remove `.mast-web-version`, `dev/tools/fetch-mast-web`, `internal/webui/`, and the `.gitignore` / `.github/surveyor.yaml` entries for them.
- Remove `./dev/tools/fetch-mast-web` from `.goreleaser.yml` (`before.hooks`) and `.github/workflows/release-images.yml`.
- Remove the `internal/webui/dist/vendor/THIRD_PARTY_LICENSES.txt` special cases from `Dockerfile` and `dev/tools/save-licenses`.
- Update `examples/embed/slim/README.md`, `dev/tools/verify-slim-deps` (remove `webui` from the `internal/` denylist regex), `AGENTS.md` (layout tree `internal/` entry), `pkg/attach/server.go` (`Options.UI` doc comment), and `pkg/compose/attach_options.go` (`AttachOptions.UI` doc comment), and regenerate `docs/PACKAGES.md`.

### Deprecate `--ui` with migration guidance {#WUI-2}

- Keep `--ui` registered in `cmd/core-agent` for the remainder of `v3.x` so existing scripts do not fail with an opaque unknown-flag error.
- Passing `--ui` without `--ui-dir` exits with `runner.ExitConfigError` and prints a concise migration message pointing to `ghcr.io/go-steer/mast-web` (`BACKEND_URL`), standalone `mast-web-server`, and `--ui-dir <path>`.
- Mark `--ui` deprecated in `cmd/core-agent/cli_help.go` and schedule removal for `v4.0`.

### Fix `--ui-dir` auth boundary and add smoke coverage {#WUI-3}

- `Server.public` (`pkg/attach/server.go:651-654`) intentionally uses exact-path matching only; do not widen `Server.public` to accept prefixes. Instead, when `Options.UI != nil`, add a dedicated read-only (`GET`/`HEAD` only, returning `405 Method Not Allowed` otherwise) `/ui` + `/ui/` prefix bypass ahead of `Auth.Middleware` — staying *inside* `loopbackHostGuard` (`pkg/attach/server.go:574-576`) and canonicalizing `r.URL.Path` (rejecting/not matching `..` escapes like `/ui/../sessions`) — so a browser can load static SPA assets on a token-authenticated attach listener while every attach API endpoint (`/sessions`, `/capabilities`, `/whoami`, `/events`, `/inject`, etc.) remains authenticated.
- Add a hermetic smoke test in `dev/smoke/` verifying that `core-agent --attach-listen 127.0.0.1:<port> --attach-token-file ... --ui-dir <tmp>` serves `GET /ui/` with `200 OK`, rejects `POST /ui/` with `405`, and rejects unauthenticated `GET /sessions` and `GET /ui/../sessions` with `401 Unauthorized`.

### Update published Web UI documentation {#WUI-4}

- Rewrite `docs/site/src/content/docs/reference/web-ui.md` to lead with the supported `mast-web` deployment paths (`ghcr.io/go-steer/mast-web` container with `BACKEND_URL` + `BACKEND_TOKEN` / IAP, and local `make dev` / `mast-web-server`), and update `docs/site/src/content/docs/reference/attach-http.md` (`GET /ui/*` auth column) to match the read-only public static-asset bypass (or remove the row under Option C).
- Fix the inaccurate `/attach` relative-path note (clarify `/` for direct attach listeners vs. `/attach` for `mast-web-server` proxy mode).
- Document `--ui` deprecation and `--ui-dir` local static-bundle serving, and add a `changelog.d/` fragment in the implementation PR.

---

## Settled decisions (do not relitigate — once approved)

1. **`core-agent` binaries and container images do not bundle `mast-web` assets.** Web UI distribution lives in `go-steer/mast-web` (`ghcr.io/go-steer/mast-web`, release tarballs, and `mast-web-server`).
2. **Release builds of `core-agent` do not fetch external UI tarballs at build time.** All build inputs come from the git tree and Go module graph (`go.sum`).
3. **Static UI routes, when mounted via `--ui-dir` / `attach.Options.UI`, are served publicly while API routes remain authenticated.** Never gate `GET /ui/` behind bearer-token middleware that browsers cannot send on initial navigation.
4. **Every supported UI flag has hermetic smoke coverage in `dev/smoke/`.**

---

## Out of scope

- Changes inside `go-steer/mast-web` (such as cutting `v0.8.0` after PR #157, renaming the `mast-web` repository, or hosting `go-steer.github.io/mast-web/app/`).
- Removing or changing the embedded Bubble Tea TUI (`core-tui`) or `cmd/core-agent-tui`.
- Changing the attach wire protocol (`pkg/attach/wire`).
- Implementing `#WUI-1` through `#WUI-4` in this PR — this PR records the assessment and proposed decision for human approval before modifying release workflows, `Dockerfile`, or CLI flags.

---

## Open decision for review

Approve **Option A** (retire embedded bundle, deprecate `--ui`, keep & fix `--ui-dir`), or direct follow-up implementation toward **Option C** (remove `--ui-dir` and `attach.Options.UI` as well) or **Option B** (keep embedding and harden SHA-256 pinning, `no_ui` tag, and `/ui/*` auth).
