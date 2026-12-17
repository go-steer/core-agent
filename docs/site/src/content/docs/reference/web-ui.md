---
title: Web UI (mast-web)
---

The browser-based operator UI for `core-agent` is [mast-web](https://github.com/go-steer/mast-web), distributed separately from `core-agent` as a distroless container image (`ghcr.io/go-steer/mast-web`) and standalone Go server (`mast-web-server`).

`core-agent`'s attach listener is strictly API-only: it does not embed `mast-web` or serve static UI files. The legacy `--ui`, `--ui-dir`, and `attach.Options.UI` surfaces were removed so that the attach listener keeps an exact-path-only public bypass (`/healthz` and `/.well-known/agent-card.json`) while `mast-web-server` handles browser auth, reverse proxying, and server-side credential injection cleanly.

## Quickstart with `ghcr.io/go-steer/mast-web`

Start `core-agent` with an authenticated attach listener:

```bash
tok=$(openssl rand -hex 32); echo "attach token: $tok"
core-agent --attach-listen 127.0.0.1:7777 --attach-token-file <(printf '%s\n' "$tok") --session-db --no-repl
```

Run `mast-web` in front of it, pointing `BACKEND_URL` at the attach listener and injecting the bearer token server-side so the browser never stores the raw daemon token:

```bash
docker run --rm -p 8080:8080 \
  -e BACKEND_URL=http://host.docker.internal:7777 \
  -e BACKEND_TOKEN="$tok" \
  ghcr.io/go-steer/mast-web:latest

open http://localhost:8080/
```

On Linux, use `--network=host` with `BACKEND_URL=http://127.0.0.1:7777` if `host.docker.internal` is not configured.

## Production auth and deployment modes

`mast-web-server` acts as a backend-for-frontend (BFF) in front of one or more `core-agent` attach listeners:

- **Static bearer token (`BACKEND_TOKEN`)** — `mast-web-server` attaches `Authorization: Bearer <token>` on proxied requests to `BACKEND_URL` so credentials stay off the browser.
- **Google OAuth / ID tokens (`google-oauth`, `google-id-token`)** — mint or forward Google credentials to Cloud Run / GKE attach endpoints without exposing tokens to client JavaScript.
- **Edge identity / IAP (`AUTH_MODE`, `X-Asserted-Caller`)** — terminate IAP or OIDC at the load balancer in front of `mast-web`, verify the caller, and forward `X-Asserted-Caller` to `core-agent` with `attach.multi_session.asserted_caller_header` enabled.

See the [`go-steer/mast-web` documentation](https://github.com/go-steer/mast-web) for full container, Kubernetes, and Cloud Run configuration.

## Local development (`mast-web-server` / `make dev`)

When iterating on `mast-web` against a local `core-agent` daemon, run `mast-web`'s dev server directly against your attach listener:

```bash
cd ~/projects/mast-web
BACKEND_URL=http://127.0.0.1:7777 BACKEND_TOKEN="$tok" make dev
```

Or build and run the standalone Go server (`mast-web-server`) with the same `BACKEND_URL` and `BACKEND_TOKEN` environment variables.

## Backend endpoint paths: `/` vs `/attach`

- **Direct `core-agent` attach listener:** serves all attach API routes directly at `/` (`/sessions`, `/capabilities`, `/whoami`, `/healthz`). When connecting a client directly to `core-agent` (such as `core-agent-tui` or `curl`), use the listener root (for example `http://127.0.0.1:7777`).
- **Through `mast-web-server`:** `mast-web-server` reverse-proxies the backend under its `API_PREFIX` (default `/attach`), so the browser SPA talks to `/attach/...` same-origin while `mast-web-server` forwards to `BACKEND_URL/...`.

## Removed flags (`--ui`, `--ui-dir`)

Older `core-agent` builds offered `--ui` (embedded `mast-web` bundle) and `--ui-dir` (local static directory on `/ui/*`). Both flags and the `pkg/attach.Options.UI` / `pkg/compose.AttachOptions.UI` / `UIDir` fields have been removed. Migrate by running `ghcr.io/go-steer/mast-web` or `mast-web-server` with `BACKEND_URL` pointed at `core-agent`'s attach listener.
