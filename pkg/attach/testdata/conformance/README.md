# SSE spec conformance fixtures

Canonical JSON shapes for events the SSE event-stream protocol
(see `core-tui/docs/sse-event-stream-protocol.md`) requires
producers to emit. Fixtures are consumed by:

- **`pkg/attach/capabilities_conformance_test.go`** — pins the
  wire format against the runtime types so a struct-tag rename
  or field reorder fails visibly.
- Downstream consumers (mast-web, core-tui) MAY mirror these
  fixtures into their own harness to verify a producer implements
  the spec correctly. The version stamp on each fixture identifies
  the minimum protocol version it targets.

## Fixture layout

Each event fixture is a single JSON document with the shape a
producer would emit on the SSE wire (i.e., the `data:` block,
decoded). Event fixture naming:
`<event-type>-<variant>-v<protocol-version>.json`. REST fixtures
follow their own convention — see "REST response fixtures" below.

| File | Event | Since |
|---|---|---|
| `capabilities-v1.4.0.json` | `capabilities` | 1.4.0 |
| `status-update-with-capabilities-v1.4.0.json` | `status-update` merge frame carrying an embedded `capabilities` hot-update | 1.4.0 |
| `wake-v1.7.0.json` | `wake` — the agent's wake signal fired (`POST /wake`, or a host calling `Agent.RequestWake` on e.g. a background alert) | 1.7.0 |
| `guardrail-trip-boundary-v1.13.0.json` | `guardrail-trip` — a guardrail halted the session; the boundary variant, which pins `halted_turn: false` | 1.13.0 |
| `guardrail-trip-cut-v1.19.0.json` | `guardrail-trip` — a per-turn cut, with the `event_id` naming its durable `guardrail-turn-trip` row (#1258) | 1.19.0 |
| `turn-error-v1.19.0.json` | `turn-error` — with the `event_id` naming its durable `turn-error` row (#1258) | 1.19.0 |
| `watchdog-alert-v1.21.0.json` | `watchdog-alert` — non-terminal watchdog alert; Warn variant pins omitted `scope` and `cleared` (#713) | 1.21.0 |

`wake` is an *edge*, not a state: there is no matching "unwake" and
nothing to reconcile on reconnect. The payload is only `at` because no
wake carries state a consumer could render — the thing that did the
waking reports itself through its own frames. Neither side promises
coalescing; two wakes microseconds apart may arrive as one frame or
two. A consumer must not assume a wake means an alert is waiting: in a
stock daemon the only producer is `POST /wake`.

`guardrail-trip` *is* a state transition, unlike `wake`, but it is no
more reconcilable from the stream: it fires once, and a client that
attaches afterwards learns the session is halted from `GET
/guardrails`, not by replaying frames. Only the boundary variant is
fixtured because the two variants differ in exactly one field and it
is the `false` one a later `omitempty` would erase. `halted_turn:
true` means the producer is about to interrupt, so a `turn-error` with
kind `canceled` follows and this event is the only thing that says
why; `false` means the turn was not cut, so `turn-complete` follows,
or nothing does when no turn was running. A consumer MUST NOT go on
inferring the trip from the turn-error: since 1.13.0 the
`cost_ceiling` and `watchdog` kinds appear only on a turn *refused* by
an already-tripped guardrail, never on the turn that tripped it.

Since 1.19.0 (#1258) both `guardrail-trip` and `turn-error` carry an
optional `event_id`: the id of the eventlog row that records the same
failure (`guardrail-trip` / `guardrail-turn-trip` / `turn-error`
authored by `agent/…`). The row replays from `?since=0` as an `agent`
frame; the typed frame does not. A client that was attached receives
both and MUST count them as one failure; a client that attached later
receives only the row. The field is absent when the session has no
eventlog.

## REST response fixtures

`rest-*.json` fixtures pin the JSON *response* shapes of the plain
HTTP endpoints the same way the event fixtures pin SSE frames
(core-agent#536 — mast-web's bundled mock invented snake_case field
names for the sessions list, its client was written against the
mock, and the drift had no fixture to fail against). They are
versioned independently of the SSE protocol: the `-v<N>` suffix is a
REST-shape version starting at 1, bumped on any wire-shape change,
with the old fixture kept frozen.

| File | Endpoint | Since |
|---|---|---|
| `rest-sessions-list-v1.json` | `GET /sessions` (the `{"sessions": [...]}` envelope; one `active` + one `idle` row) | v1 |
| `rest-sessions-list-v2.json` | `GET /sessions` with the optional `title` on rows (protocol 1.6.0, #808) — the titled row pins the field name, the untitled one pins its absence | v2 |
| `rest-create-session-v1.json` | `POST /sessions` → 201 body. Frozen: no longer emitted, still decoded (`TestConformance_RESTCreateSessionV1_StillDecodes`) | v1 |
| `rest-create-session-v2.json` | `POST /sessions` → 201 body with `max_inject_bytes` advertising the daemon's `/inject` and `/resume` body cap (protocol 1.22.0, #1678) | v2 |
| `rest-whoami-v1.json` | `GET /whoami` (asserted-proxy variant — populates the `omitempty` fields) | v1 |
| `rest-subagent-events-v1.json` | `GET /sessions/{app}/{sid}/agents/{name}/events` (a truncated page — populates `next_since` + `truncated`). Frozen: no longer emitted, still decoded (`TestConformance_RESTSubagentEventsV1_StillDecodes`) | v1 |
| `rest-subagent-events-v2.json` | Same endpoint and envelope under ADK v2: the embedded `event` uses ADK's camelCase keys with zero values omitted (`"id"`, `"content"`, `"invocationId"`, `"actions": {}`) instead of v1's untagged `"ID"`, `"Content"`, … with every zero field spelled out. The same change reaches every SSE `agent` frame | v2 |
| `rest-session-acl-v1.json` | `GET` / `PATCH /sessions/{app}/{sid}/acl` → 200 body (protocol 1.10.0, #797) | v1 |
| `rest-perms-respond-v1.json` | `POST /sessions/{app}/{sid}/perms/respond` → 200 body, attributed variant (populates the `omitempty` `approver`; protocol 1.10.0, #830) | v1 |
| `rest-session-title-v1.json` | `POST /sessions/{app}/{sid}/title` → 200 body, persisted variant (protocol 1.10.0, #808) | v1 |
| `rest-inject-v1.json` | `POST /sessions/{app}/{sid}/inject` → 200 body, deferred variant (pins `woke: false`; protocol 1.10.0, #698) | v1 |
| `rest-status-v1.json` | `GET /sessions/{app}/{sid}/status` → 200 body, parked-mid-turn variant (protocol 1.12.0, #896). Frozen: no longer emitted, still decoded (`TestConformance_RESTStatusV1_StillDecodes`) | v1 |
| `rest-status-v2.json` | `GET /sessions/{app}/{sid}/status` → 200 body, parked-mid-turn variant with zero `next_wake_at` omitted via `omitzero` (protocol 1.22.0, #939) | v2 |
| `rest-stop-agent-v1.json` | `POST /sessions/{app}/{sid}/agents/{name}/stop` → 200 body, already-finished variant (pins `stopped: false`; protocol 1.12.0, #897) | v1 |

Pinned by `rest_conformance_test.go`; add new REST fixtures there
following the same construct-marshal-diff pattern (plus, where a
handler assembles its envelope inline, a live-handler key-set test —
see the sessions-list pair).

`title` is `omitempty`: a row without one is a session that has no
title, not a session whose title is `""`. Clients fall back to the
session ID, which is what they showed before v2 existed — and they will
take that path often (pre-1.6.0 daemons, sessions before their first
turn, deployments with titling switched off).

`max_inject_bytes` on `rest-create-session-v2.json` is always present
and positive — it reports the daemon's resolved `/inject` and `/resume`
request-body limit in bytes (`65536` by default, or configured
`attach.max_inject_bytes` up to `131072`). Callers talking to an older
daemon that emits the frozen v1 shape (without `max_inject_bytes`)
should assume the pre-#1676 fixed 8 KiB cap.

`viewers` and `contributors` on the ACL fixture are the opposite
convention to `title`: always present, `[]` rather than `null` when
empty. This is the one endpoint whose entire job is reporting who is on
the ACL, and an owner-only ACL — the shape every new session starts
with — is the common case, not an edge, so a client should not need a
nil check to walk it. The request body of `PATCH` is a different shape
and deliberately unpinned: there, an *omitted* list means "leave this
one alone" and `[]` means "clear it", which is what makes it a PATCH.

`state` and `turn_in_flight` on the status fixture answer different
questions and a client needs both. `state` is one of
`running | deferred | paused | idle`, mutually exclusive, with pause
outranking running; `turn_in_flight` is true whenever a turn is
executing, including while the session is parked. The fixture pins the
combination that only exists because they are separate — parked, with
the interrupted turn still running.

The frozen v1 fixture carries `next_wake_at` as `0001-01-01T00:00:00Z`
on a session that is not deferred, because `encoding/json`'s `omitempty`
does not apply to a struct — every daemon before protocol 1.22.0 emitted
both `time.Time` fields unconditionally. As of protocol 1.22.0 (#939),
`rest-status-v2.json` pins the `omitzero` shape: `next_wake_at` is
present only when `state` is `deferred`, and `paused_since` only when
`state` is `paused`. Clients talking to mixed-vintage daemons must still
accept both absence and the zero value `0001-01-01T00:00:00Z`.

`stopped` on the stop-agent fixture is a claim about the *call*, not
about the subagent: false means it had already reached a terminal
status when the request arrived. The 200 is what says it is no longer
running. 404 on that route means only that no subagent by that name was
ever registered — a finished one keeps its handle, so it answers 200.

Timestamp fields (`last_touched_at`) are RFC 3339 with arbitrary
sub-second precision and zone offset — active rows carry the
daemon's local offset, persisted rows typically UTC. Parse them;
don't pattern-match a fixed layout off the fixture examples. The
zero value `0001-01-01T00:00:00Z` means "never touched", not year 1.

## Adding a new fixture

1. Add the file under `pkg/attach/testdata/conformance/` following
   the naming convention above.
2. Add (or extend) a test case in
   `pkg/attach/capabilities_conformance_test.go` that constructs
   the runtime type, marshals it, and diffs against the fixture
   using `canonicalizeJSON`.
3. Bump the fixture version stamp when the wire shape changes.
   Fixtures are frozen to their spec version — a v1.4.0 fixture
   must round-trip against a v1.4.0-speaking producer indefinitely.

## Why this lives here (and not in `core-tui`)

The sibling issue (`core-tui#…`) is landing the cross-repo harness
that will host the shared spec-adjacent fixtures. Until then, these
files live in-tree so the core-agent side has a place to pin the
wire format. When the shared harness lands, this directory becomes
the canonical source and downstream consumers mirror it.
