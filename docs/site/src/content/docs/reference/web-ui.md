---
title: Web UI (mast-web & --ui-dir)
---

[mast-web](https://github.com/go-steer/mast-web) is the browser-based operator UI for `core-agent` over the HTTP/SSE attach protocol. `core-agent` binaries and container images do **not** bundle `mast-web` assets; deploy `mast-web` alongside the daemon via its container image or standalone server, or mount a local static build with `--ui-dir` during development.

## Production & cluster deployments (`ghcr.io/go-steer/mast-web`)

The recommended deployment runs [`ghcr.io/go-steer/mast-web`](https://github.com/go-steer/mast-web/pkgs/container/mast-web) (a distroless static image bundling `mast-web-server` and the SPA) in front of `core-agent`:

```bash
# 1. Start core-agent with an authenticated attach listener
tok=$(openssl rand -hex 32)
core-agent --attach-listen 127.0.0.1:7777 \
  --attach-token-file <(printf '%s\n' "$tok") \
  --session-db --no-repl

# 2. Run mast-web in reverse-proxy mode (browser never holds the attach token)
# Linux (shares host loopback so Host stays 127.0.0.1:7777):
docker run --rm --network=host \
  -e LISTEN=:8080 \
  -e BACKEND_URL=http://127.0.0.1:7777 \
  -e BACKEND_TOKEN="$tok" \
  ghcr.io/go-steer/mast-web:latest

# macOS / Windows Docker Desktop: add `"attach": { "allowed_hosts": ["host.docker.internal"] }`
# to .agents/config.json so core-agent's loopback Host guard accepts the proxied Host header
# (otherwise requests return 421 Misdirected Request), then run:
docker run --rm -p 8080:8080 \
  -e BACKEND_URL=http://host.docker.internal:7777 \
  -e BACKEND_TOKEN="$tok" \
  ghcr.io/go-steer/mast-web:latest
```

`mast-web-server` proxies `/attach/*` same-origin to `BACKEND_URL` and injects the attach credential server-side, eliminating CORS configuration and keeping the bearer token out of browser `localStorage`. In hosted multi-user deployments (Cloud Run, GKE, or behind an identity proxy), `mast-web-server` also terminates edge auth (`AUTH_MODE=iap-jwt` or `proxy-header`), forwards `X-Asserted-Caller`, and supports `BACKEND_AUTH=bearer|google-oauth|google-id-token` and `SSE_MAX_LIFETIME`. See the [mast-web deployment guide](https://github.com/go-steer/mast-web) for full configuration.

## Local development (`--ui-dir` or `mast-web` `make dev`)

For local iteration on `mast-web` without running a separate container, either run `make dev` from a `mast-web` checkout or mount its built `dist/` directory directly onto the attach listener with `--ui-dir`:

```bash
# Build mast-web static assets
cd ~/projects/mast-web && make build   # populates dist/

# Serve them at /ui/* on core-agent's attach listener
tok=$(openssl rand -hex 32); echo "attach token: $tok"
core-agent --attach-listen 127.0.0.1:7777 \
  --attach-token-file <(printf '%s\n' "$tok") \
  --session-db --ui-dir ~/projects/mast-web/dist

# Open in browser
open http://localhost:7777/ui/
```

When connecting directly to `core-agent`'s attach listener (rather than through `mast-web-server`'s reverse proxy), set the backend endpoint to `http://localhost:7777` (or `/` for same-origin relative URLs) and supply the attach bearer token. (`core-agent` mounts attach API routes at `/` — `/sessions`, `/capabilities`, `/status` — whereas `/attach` is `mast-web-server`'s `API_PREFIX` reverse-proxy prefix.)

## Auth & security boundary for `--ui-dir`

When `--ui-dir` (or `attach.Options.UI` in Go) is configured:

- **`GET` / `HEAD` `/ui` and `/ui/*` bypass transport auth** so a browser can load `index.html` and static JS/CSS assets on a token-authenticated listener without hitting `401 Unauthorized` on initial page navigation. `/ui` redirects (`301`) to `/ui/`.
- **Mutating methods (`POST`, `PUT`, `DELETE`, `PATCH`) on `/ui` and `/ui/*` return `405 Method Not Allowed`.**
- **Path-traversal protection and DNS-rebinding defense still apply.** The UI bypass rejects `..` segments and backslashes (letting traversal attempts such as `/ui/../sessions` fall through to transport auth → `401`) and runs inside the loopback `Host`-header guard (`421` on non-loopback `Host` headers).
- **Every attach API route (`/sessions`, `/capabilities`, `/whoami`, `/events`, `/inject`, etc.) remains authenticated** under `--attach-token-file`, `--attach-token`, mTLS, or multi-session bearer auth.

## `--ui` deprecation (removed in v4.0)

`core-agent` previously accepted a bare `--ui` flag to serve a release-time `//go:embed` copy of `mast-web`. Embedded `mast-web` assets have been retired so `core-agent` releases and `mast-web` releases ship independently without build-time tarball fetches or version-pin lag.

- Passing `--ui` without `--ui-dir` exits with a configuration error and points to `ghcr.io/go-steer/mast-web`, standalone `mast-web-server`, and `--ui-dir <path>`.
- Passing `--ui` alongside `--ui-dir <path>` prints a deprecation notice and serves the `--ui-dir` directory.
- The `--ui` flag will be removed in `v4.0`.
