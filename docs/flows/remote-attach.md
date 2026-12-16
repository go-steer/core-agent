# Flow: remote attach

**Sign-off (draft — awaiting maintainer verification):** checked against `bb7822c4` (replace with `**Signed off:** @mastersingh24, YYYY-MM-DD, <short-sha>` on review).

This walkthrough traces how a daemon serves sessions over HTTP/SSE (`--attach-listen` or `--attach-unix-socket`), how `pkg/attach` stays decoupled from `pkg/agent` and `pkg/usage`, and how `cmd/core-agent-tui` round-trips turns, live events, and permission prompts.

## 1. Server wiring (`cmd/core-agent`, `pkg/compose`, `pkg/attachadapter`)

1. `compose.BuildAttachOptions` expands environment variables on `config.Config.Attach` into `compose.AttachOptions`; `cmd/core-agent` overlays CLI flags onto it and maps the result into `attach.Options`.
2. `compose.BuildMultiSessionAuthnWithToken` constructs the `auth.Authenticator` (`auth.NewBearerTokenAuth` over `auth.LoadUsersFile` or single-token identity) and fallback `auth.Caller`.
3. Each `*agent.Agent` is wrapped by `attachadapter.New` (with `attachadapter.WithPromptBroker`, `attachadapter.WithMemoryProvider`, `attachadapter.WithSkillsProvider`, `attachadapter.WithMCPProvider`, `attachadapter.WithPricingProvider`, `attachadapter.WithReloader`, `attachadapter.WithReplanner`) and registered in `attach.SessionRegistry` via `attach.SessionRegistry.Register` or `attach.SessionRegistry.RegisterOwnedWithCancel`.
4. Multi-session daemons wire `compose.BuildSessionFactory` and `compose.BuildSessionResumer` onto `attach.Options`. Optional peer hubs construct `attach.NewPeerRegistry` / `attach.NewPeerRegistryWithState`; spoke daemons self-register via `attach.NewPeerClient`.

## 2. How `pkg/attach` avoids importing `pkg/agent` and `pkg/usage`

Three packages enforce the import boundary (`pkg/attach` imports neither `pkg/agent` nor `pkg/usage`):

- **`pkg/attach/wire`:** Holds shared SSE event names and JSON payload types (`wire.EventCapabilities`, `wire.EventStatusUpdate`, `wire.EventUsageUpdate`, `wire.EventInbox`, `wire.EventTurnComplete`, `wire.EventTurnError`, `wire.EventPause`, `wire.EventWake`, `wire.EventGuardrailTrip`, `wire.EventWatchdogAlert`, `wire.EventAgent`; `wire.StatusUpdate`, `wire.UsageUpdate`, `wire.TurnComplete`, `wire.TurnError`) plus agent-side projection interfaces (`wire.AgentsProvider`, `wire.SubagentSpawner`). `pkg/agent` emits typed events through `pkg/attach/wire` without importing `pkg/attach`.
- **`pkg/attach`:** Defines narrow interfaces (`attach.Registrant`, `attach.ContextInjector`, `attach.OperatorEventTarget`, `attach.StatusProvider`, `attach.UsageProvider`, `attach.ToolsProvider`, `attach.PermsProvider`, `attach.PermsController`, `attach.PromptBrokerProvider`, `attach.GuardrailProvider`, `attach.GuardrailResetter`, `attach.SessionResumer`) and wire-shaped projections (`attach.UsageInfo`, `attach.StatusInfo`, `attach.GuardrailInfo`, `attach.PermsInfo`).
- **`pkg/attachadapter`:** The single bridge that imports `pkg/agent`, `pkg/usage`, and `pkg/attach`, adapting `*agent.Agent` and `*usage.Tracker` onto `attach.Registrant` and every optional provider/controller interface.

## 3. HTTP server and middleware stack (`pkg/attach`)

`attach.NewServer` validates non-loopback auth (`attach.Options.Authenticated`), hooks `attach.SessionRegistry.SetEvictHook` to retire idle SSE broadcasters, and binds via `attach.Server.Bind` -> `attach.Server.Serve`. Every request passes through:

1. OTel HTTP instrumentation (skipping high-frequency polling GETs).
2. Loopback DNS-rebinding Host guard (on loopback TCP listeners).
3. Public bypass for `GET /healthz` (`attach.HealthzPath`) and `GET /.well-known/agent-card.json`.
4. `attach.AuthConfig.Middleware`: constant-time `X-Attach-Token` / `Authorization: Bearer` validation and `ReadOnly` write blocking (mTLS enforced at TLS handshake via `attach.AuthConfig.LoadTLSConfig`).
5. Caller middleware: runs `auth.Authenticator`, processes `X-Asserted-Caller` (`auth.WithCaller`, `auth.WithProxyBy`), and rejects unauthenticated requests when multi-session auth is required.
6. Browser write CSRF check, then route dispatch guarded by `auth.Authorize` against the session ACL:
   - Sessions: `GET /sessions`, `POST /sessions`, `DELETE /sessions/{app}/{sid}`.
   - Events & turn control: `GET /sessions/.../events?since=N` (SSE), `POST /sessions/.../inject`, `/wake`, `/interrupt`, `/pause`, `/resume`, `/agents/{name}/stop`.
   - Permissions & guardrails: `GET /sessions/.../perms/stream` (SSE), `POST /sessions/.../perms/respond`, `/perms`, `/perms/{allow,deny,mode}`, `/guardrails`, `/guardrails/reset`.
   - Operator state & peers: `/status`, `/usage`, `/tools`, `/agents`, `/subagents`, `/memory`, `/skills`, `/mcp`, `/pricing`, `/acl`, `/title`, `/reload`, `/slash/*`, `/peers`.

## 4. Client side (`cmd/core-agent-tui`)

1. `cmd/core-agent-tui` resolves credentials (`attachclient.ResolveToken`), parses `http://`, `https://`, or `unix://` (`attachclient.ParseURL`), and builds `attachclient.NewWithCredentials` (separate HTTP clients for short RPCs, 5-minute `/slash/*` calls, and body-timeout-free SSE streams).
2. Resolves the target session via direct path, `attachclient.Client.NewSession`, or an interactive picker over `attachclient.Client.ListSessions` and `attachclient.Client.ListPeers`.
3. Wraps the client in `coretuiremote.NewWithClientFactory`, binds permission prompts with `coretuiremote.Adapter.BindPrompts`, pre-fetches static feeds (`coretuiremote.Adapter.FetchMemory`, `coretuiremote.Adapter.FetchSkills`, `coretuiremote.Adapter.FetchMCPServers`, `coretuiremote.Adapter.FetchPermissionMode`), and launches `core-tui`.

## 5. Turn and event round-trip over HTTP/SSE

1. **Submit:** `coretuiremote.Adapter.Inject` (or `coretuiremote.Adapter.Run`) calls `attachclient.Client.Inject` -> `POST /sessions/.../inject` (`attach.InjectRequest`).
2. **Execute:** The server checks drain state and `auth.ActionSessionWrite`, resolves `auth.Caller`, and calls `attachadapter.Adapter.InjectAsContextWithID` -> `agent.Agent.InjectAsContextWithID`. That enqueues the message, emits `wire.EventInbox`, and wakes `runner.WakeLoop`, which runs `agent.Agent.Run` and writes events to `eventlog.Handle.Service`.
3. **Stream:** `coretuiremote.Adapter.Events` calls `attachclient.Client.Stream` -> `GET /sessions/.../events?since=N`. The server's per-session broadcaster delivers boot frames (`capabilities`, `status-update`, `usage-update`), wires `attach.OperatorEventTarget.SetOperatorEventEmitter`, tails `eventlog.Stream.Watch`, replays history via `eventlog.Stream.Since`, and streams `attach.Frame` payloads (holding terminal `turn-complete`/`turn-error` behind a log-head barrier). On disconnect, `coretuiremote.Adapter.Events` reconnects with backoff from its last seen `Seq`.

## 6. Permission prompt round-trip

1. **Pause:** When a gated tool needs approval, `permissions.Gate` calls `attach.PromptBroker.AskApproval` (wired via `permissions.Gate.DeriveForSession` / `permissions.Gate.SetPrompter` and exposed by `attachadapter.WithPromptBroker`), which broadcasts an `attach.PromptFrame` and blocks.
2. **Stream to client:** `attachclient.Client.PromptStream` (`GET /sessions/.../perms/stream`) receives `attach.PromptFrame` events and opens the TUI modal.
3. **Respond and unblock:** The client sends `attachclient.Client.RespondToPrompt` / `attachclient.Client.DenyPrompt` -> `POST /sessions/.../perms/respond` (`attach.PromptResponse`). The server authorizes `auth.ActionSessionWrite`, converts the decision with `attach.DecisionFromWire`, attributes the caller, and calls `attach.PromptBroker.RespondWith`, unblocking the waiting tool call.
