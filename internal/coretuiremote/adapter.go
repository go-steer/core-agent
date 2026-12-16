// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package coretuiremote adapts a remote core-agent (reached over the
// pkg/attach HTTP+SSE protocol via internal/attachclient) into a
// go-steer/core-tui Agent. cmd/core-agent-tui constructs an Adapter,
// hands it to coretui.Run, and from the operator's seat the result
// is indistinguishable from the in-process bubble-tea TUI — same
// status line, same slash dispatch, same chat view — driven by a
// remote agent reachable over HTTP/SSE.
//
// See docs/archive/core-tui-adapter-design.md for the design rationale.
package coretuiremote

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"net"
	"strings"
	"sync"
	"time"

	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	coretui "github.com/go-steer/core-tui/tui"

	"github.com/go-steer/core-agent/v3/pkg/attach"

	"github.com/go-steer/core-agent/v3/internal/attachclient"
	"github.com/go-steer/core-agent/v3/internal/coretuievent"
)

// Adapter wraps an attachclient.Client to satisfy coretui.Agent and
// the capability interfaces the remote TUI can usefully implement.
// The adapter does NOT cache state — every method does the HTTP
// round-trip on demand so the operator sees fresh data after, e.g.,
// /pricing refresh on the server side.
//
// Construct via New(client, sessionPath). Pass the result to
// coretui.Run as Options.Agent + any optional capability fields.
type Adapter struct {
	client      *attachclient.Client
	sessionPath string // e.g., "/sessions/core-agent/abc123" or "/sessions/abc123"

	// turnInput reads what core-tui stamped on a Run's context. nil is
	// coretui.TurnInputFrom; tests substitute it, since only core-tui
	// can stamp its own context.
	turnInput func(context.Context) (coretui.TurnInput, bool)

	// connectedAt is set at construction time and used to filter out
	// the broadcaster's historical replay (since=0 streams every
	// frame from the start of the log). Events with Timestamp older
	// than connectedAt - replayGrace are discarded; the operator
	// sees an empty scrollback on attach + only NEW events from
	// that moment on. History remains queryable via sqlite or
	// `core-agent attach`; an explicit "show history" mode can come
	// later as a coretui option.
	connectedAt time.Time

	// lastSeq tracks the eventlog cursor across Run() invocations so
	// re-issuing Run() inside one Adapter doesn't re-yield earlier
	// turns' events. Protected by mu.
	mu      sync.Mutex
	lastSeq int64

	// daemonProtocol is the protocol_version from the most recent
	// `capabilities` frame on this adapter's event stream, or "" before
	// one has arrived. Protected by mu. The prompt bridge reads it to
	// decide whether the daemon can take a deny's reason (1.15.0+); see
	// DaemonProtocolVersion.
	daemonProtocol string
	// protocolKnown is closed, once, when the first `capabilities`
	// frame has been read (protocolOnce guards the close). The prompt
	// bridge waits on it briefly so a prompt already pending at attach
	// time isn't decided before the version is known. Nil on a bare
	// &Adapter{} literal, which only tests build.
	protocolKnown chan struct{}
	protocolOnce  sync.Once

	// failureSeen / failureOrder are the event ids of the durable
	// failure rows already rendered, from either the row or the typed
	// frame naming it (#1258), so a cut seen both ways renders once.
	// Bounded FIFO; see failure_rows.go. Protected by mu.
	failureSeen  map[string]struct{}
	failureOrder []string

	// usage caches the remote's totals (see capabilities.go).
	// coretui.UsageTracker is queried on every TUI render; the cache
	// keeps the network traffic bounded.
	usage usageCache

	// status caches the remote's StatusReporter snapshot. Like usage,
	// coretui pulls Status() on every render (view.go's status header);
	// the cache + background refresh keep that render path off the
	// network so a slow/wedged daemon can't stall the bubble-tea event
	// loop. See capabilities.go.
	status statusCache

	// pause holds the last-known state of the session's pause gate,
	// served to core-tui's PauseState poll without touching the
	// network. Written by the SSE read loop and by the /pause +
	// /resume acks; see pause.go.
	pause pauseCache

	// subagents caches the remote's SubagentReporter roster. core-tui
	// v0.20.0 folded that roster read into the same once-a-second
	// hostSnapshot refresh that already drove Status/UsageTracker, so
	// this read went from "operator typed /subagents" to a standing
	// 1 Hz poll — same cache treatment, same reason. See capabilities.go.
	subagents subagentCache

	// lastTurn snapshots the most recent turn's per-event
	// UsageMetadata so coretui.UsageTracker.LastTurn() has something
	// to surface in the per-turn footer's "Last turn" row. Captured
	// in Run() when we see a non-partial event carrying usage.
	// Protected by mu (the same one guarding lastSeq).
	lastTurn coretui.Usage

	// pricing cache — lazily populated from the /pricing attach
	// endpoint so we can compute per-event cost client-side. The
	// server-side pricing layer computes the same number into the
	// session tracker; we mirror it locally so the per-turn footer
	// shows "$X.XX" without a round-trip per event. Refreshed on
	// the first event with usage that arrives after a pricing
	// fetch attempt.
	pricingFetched bool
	pricingModel   string
	pricingIn      float64 // input $ per Mtok
	pricingOut     float64 // output $ per Mtok

	// reconnectKick is a buffered-1 channel Inject sends to so that
	// Events() can pre-empt its backoff sleep and try to reconnect
	// immediately when the operator types. Without it, an operator
	// who submits a prompt while Events() is in a 30s backoff sees
	// no response until the timer expires. Buffered so Inject never
	// blocks; if the channel is full (signal already pending) the
	// non-blocking send drops cleanly.
	reconnectKick chan struct{}

	// wakeCh carries the daemon's `wake` SSE frames (protocol 1.7.0,
	// #802) to core-tui's WakeRequester subscription. Written by the
	// frame loops with a non-blocking send, read by exactly one
	// consumer: the tea.Cmd core-tui re-arms after every wake.
	//
	// Buffered 1, drop-on-full, and never closed:
	//
	//   - Buffered so the SSE read loop can hand off a wake while
	//     core-tui is between listener re-arms, which is the common
	//     case rather than a rare one (the Cmd is only listening
	//     during the window between receives).
	//   - Non-blocking because the alternative is letting an absent or
	//     wedged TUI consumer stall the loop that also carries model
	//     output. Dropping a redundant "look now" is strictly better
	//     than freezing the stream that would show what to look at.
	//   - Dropping is the same guarantee local mode already gives:
	//     agent.wakeSignal is itself buffered-1 drop-on-full, so
	//     coalescing under a burst is the semantics core-tui is
	//     written against ("makes no promise about coalescing").
	//   - Never closed because the adapter outlives no lifecycle event
	//     that would justify it, and core-tui's listener treats a
	//     closed channel as "subscription over, permanently."
	wakeCh chan struct{}

	// injectErrs is a buffered channel for surfacing Inject failures
	// into the chat scrollback as RoleError rows via the LiveAgent
	// Events iterator. Without this, an inject that fails (daemon
	// down, network drop) returns its error to coretui — which
	// silently swallows the error today, leaving the operator
	// staring at a textarea that accepted their prompt with no
	// indication anything went wrong. The Events() loop drains
	// this channel alongside frames and yields each error as a
	// transient (zero Event, err) pair.
	injectErrs chan error

	// clientFactory returns fresh *attachclient.Clients pointing at
	// arbitrary daemon endpoints (base URLs), using the same auth
	// policy the operator picked at startup (--auth mode, --token env
	// var). Populated by NewWithClientFactory — cross-daemon Sessions
	// + SwitchToSession + /attach depend on it. Nil when constructed
	// via the bare New (single-daemon mode); in that case peer
	// enumeration is skipped, cross-daemon SwitchToSession errors,
	// and /attach errors with a hint. See issue #246.
	clientFactory ClientFactory

	// endpointByID caches the daemon base URL each enumerated session
	// lives on, populated by Sessions() when it fans out to peers.
	// SwitchToSession looks this up to decide whether the target is
	// local (empty / missing → use a.client) or peer (non-empty →
	// call clientFactory). Reset on every Sessions() call so stale
	// peer rows don't accumulate. Protected by mu.
	endpointByID map[string]string

	// brander turns a sessionPath into the *coretui.Branding the
	// SwitchTarget carries on /switch. Wired by cmd/core-agent-tui
	// (which owns the wordmark + AgentIdentity formatting rules) via
	// SetBrander. Nil = don't populate SwitchTarget.Branding, which
	// leaves the outgoing session's chrome in place (issue #274).
	brander func(sessionPath string) *coretui.Branding

	// trustedPeerHosts lists extra hostnames (no port) whose
	// hub-advertised peer endpoints receive the operator's
	// credentials (#384). Endpoints on the hub's own host are always
	// trusted; anything else connects credential-less so a hostile
	// registrant can't exfiltrate the operator's bearer/OAuth token
	// by publishing an attacker endpoint on the hub. Set via
	// SetTrustedPeerHosts; protected by mu; propagated to Adapters
	// returned from SwitchToSession.
	trustedPeerHosts []string

	// view records which Adapter core-tui is showing. It is shared by
	// every Adapter one operator session hops through (handOff passes
	// it on), so an option wired once at startup can tell that the
	// operator has since switched away. See FetchPermissionMode.
	view *viewedSession

	// prompts is the permission-prompt wiring BindPrompts installs,
	// shared like view by every Adapter one operator session hops
	// through. Nil when prompts are not bound (tests, mostly).
	prompts *promptBinding
	// prompter is this session's own prompter: what a SwitchTarget to
	// this Adapter hands core-tui, and what its bridge asks through.
	// Built by BindPrompts for the first session and by handOff for
	// each one after. Never reassigned once core-tui can see it.
	prompter remotePrompter
}

// viewedSession is the Adapter core-tui currently shows.
type viewedSession struct {
	mu  sync.Mutex
	cur *Adapter
}

func (v *viewedSession) get() *Adapter {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.cur
}

func (v *viewedSession) set(a *Adapter) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.cur = a
}

// handOff marks next as the session core-tui is about to show, and has
// it carry the shared view. Every site that hands core-tui a
// SwitchTarget calls it. It runs before core-tui applies the switch;
// if a switch were then not applied, the view would name a session the
// operator is not looking at, and FetchPermissionMode's chip would
// refuse rather than act, which is the safe direction.
//
// It also gives next a prompter of its own when prompts are bound, for
// the SwitchTarget to carry (#1183). Building one starts nothing: next's
// bridge only runs once core-tui applies the switch and calls Events,
// so a target that is never applied leaves nothing behind.
func (a *Adapter) handOff(next *Adapter) {
	if a.prompts != nil {
		next.prompts = a.prompts
		next.prompter = a.prompts.newPrompter()
	}
	if a.view == nil { // a bare &Adapter{} literal, test-only
		return
	}
	next.view = a.view
	a.view.set(next)
}

// ClientFactory constructs a fresh *attachclient.Client pointing at
// a daemon base URL, reusing whatever auth policy the operator
// picked at startup. The closure lives in cmd/core-agent-tui where
// --auth / --token flag parsing owns the credential-strategy choice,
// so the adapter stays free of auth concerns. See issue #246.
//
// endpoint is a bare daemon URL (e.g. "http://otherhost:7778"),
// NOT a session-path-qualified URL. The caller composes sessionPath
// separately when constructing the switched-to Adapter.
type ClientFactory func(endpoint string) (*attachclient.Client, error)

// replayGrace is the slack we allow when discarding historical
// events by timestamp. Frames whose Timestamp is older than
// (connectedAt - replayGrace) are considered replay; newer ones
// pass through. The grace covers clock skew between server +
// client and any events that happened in the last second before
// connect (rare but plausible — a model turn was finishing as we
// attached).
const replayGrace = 2 * time.Second

// New returns an Adapter that drives sessionPath against client.
// sessionPath is the attach path prefix the operator picked at
// connect time — either /sessions/<sid> (shortcut form) or
// /sessions/<app>/<sid> (qualified). The adapter passes it verbatim
// to every attachclient call.
//
// Constructed via New the adapter is single-daemon: Sessions()
// enumerates only the daemon `client` points at, and cross-daemon
// switch capabilities (peer sessions in the picker, /attach <url>)
// are disabled. Use NewWithClientFactory to enable multi-daemon
// support.
func New(client *attachclient.Client, sessionPath string) *Adapter {
	a := &Adapter{
		client:        client,
		sessionPath:   sessionPath,
		connectedAt:   time.Now(),
		reconnectKick: make(chan struct{}, 1),
		injectErrs:    make(chan error, 8),
		wakeCh:        make(chan struct{}, 1),
		protocolKnown: make(chan struct{}),
		view:          &viewedSession{},
	}
	a.view.set(a)
	return a
}

// SetBrander wires the brander closure the Adapter uses when it
// builds a SwitchTarget on /switch (issue #274). The closure receives
// the incoming session's attach path (e.g. "/sessions/core-agent/abc")
// and returns the Branding to display. Nil clears the wiring; the
// SwitchTarget then leaves Branding unset and core-tui keeps the
// outgoing session's chrome — the pre-fix behavior. The wiring
// propagates to Adapters returned from SwitchToSession so subsequent
// hops keep the same branding rules.
func (a *Adapter) SetBrander(fn func(sessionPath string) *coretui.Branding) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.brander = fn
}

// SetTrustedPeerHosts wires the client-side trusted-peers list
// (#384): hostnames (no port, case-insensitive) whose hub-advertised
// peer endpoints may receive the operator's credentials on peer
// enumeration and /switch. The hub's own host is always trusted and
// need not be listed. Nil/empty resets to hub-host-only. Propagates
// to Adapters returned from SwitchToSession so subsequent hops keep
// the same policy.
func (a *Adapter) SetTrustedPeerHosts(hosts []string) {
	cp := make([]string, len(hosts))
	copy(cp, hosts)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.trustedPeerHosts = cp
}

// trustedPeerHostsSnapshot returns a copy of the trusted-hosts list
// for propagation to a switched-to Adapter.
func (a *Adapter) trustedPeerHostsSnapshot() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	cp := make([]string, len(a.trustedPeerHosts))
	copy(cp, a.trustedPeerHosts)
	return cp
}

// peerClientFor returns a Client for a hub-advertised peer endpoint,
// deciding whether the operator's credentials ride along (#384).
// Credentials attach only when the endpoint's hostname matches the
// hub's own hostname or an entry in the trusted-peers list; every
// other endpoint gets a credential-less Client. Rationale: peer rows
// are attacker-influenceable data (any registrant on the hub can
// publish an arbitrary endpoint), so connecting to them with the
// operator's bearer/OAuth token hands the token to whoever registered
// the row. Operator-typed /attach <url> is deliberately NOT routed
// through this gate — an explicitly typed URL is operator intent and
// uses the credentialed factory.
func (a *Adapter) peerClientFor(endpoint string) (*attachclient.Client, error) {
	if a.clientFactory == nil {
		return nil, fmt.Errorf("peerClientFor: clientFactory not wired")
	}
	parsed, err := attachclient.ParseURL(endpoint)
	if err != nil {
		return nil, err
	}
	if a.trustPeerEndpointHost(parsed.Host) {
		return a.clientFactory(endpoint)
	}
	debugf("peer endpoint %s: host not trusted (hub host or --trusted-peers); connecting credential-less", endpoint)
	return attachclient.NewWithCredentials(parsed, attachclient.BearerCreds{}, 0), nil
}

// trustPeerEndpointHost reports whether a peer endpoint hostPort may
// receive operator credentials: hostname match (port-insensitive,
// case-insensitive) with the hub's host or with any configured
// trusted peer host.
func (a *Adapter) trustPeerEndpointHost(hostPort string) bool {
	host := hostnameOnly(hostPort)
	if host == "" {
		return false
	}
	if hub := hostnameOnly(a.client.URL.Host); hub != "" && strings.EqualFold(host, hub) {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, t := range a.trustedPeerHosts {
		if strings.EqualFold(host, strings.TrimSpace(t)) {
			return true
		}
	}
	return false
}

// hostnameOnly strips a port (and IPv6 brackets) from a host:port
// string. Returns the input when no port is present.
func hostnameOnly(hostPort string) string {
	if h, _, err := net.SplitHostPort(hostPort); err == nil {
		return h
	}
	return strings.Trim(hostPort, "[]")
}

// NewWithClientFactory returns a multi-daemon-capable Adapter
// (issue #246). Behaves identically to New for single-daemon flows
// (Run, Events, all the read/write endpoints on `client`) but
// additionally uses factory to construct fresh Clients when the
// operator switches to a peer-registered daemon via /switch or
// direct-jumps via /attach <url>. The factory closure typically
// captures the operator's --auth mode + --token so peer clients
// authenticate the same way the startup client did.
//
// Pass nil factory to get the same behavior as bare New — the
// adapter falls back to single-daemon mode.
func NewWithClientFactory(client *attachclient.Client, sessionPath string, factory ClientFactory) *Adapter {
	a := New(client, sessionPath)
	a.clientFactory = factory
	return a
}

// inject sends one turn's prompt, saying how much of it the operator
// wrote (#1230). core-tui expands @-references by appending the files
// after the operator's words, so TurnInput.Typed is a prefix of the
// prompt, and only that prefix may count toward the daemon's auto-mode
// approver task. Anything else claims none of the prompt: a Typed that
// is not a prefix, a Run core-tui did not stamp, and an auto-continue
// turn. That last one cannot happen here today (this adapter is no
// InboxDrainer, so core-tui never builds one in attach mode); the check
// is there for the day it can. A pre-1.18.0 daemon ignores the field.
func (a *Adapter) inject(ctx context.Context, prompt string) error {
	from := a.turnInput
	if from == nil {
		from = coretui.TurnInputFrom
	}
	n := 0
	if in, ok := from(ctx); ok && !in.AutoContinue && strings.HasPrefix(prompt, in.Typed) {
		n = len(in.Typed)
	}
	return a.client.InjectTask(ctx, a.sessionPath, prompt, n)
}

// Run satisfies coretui.Agent. Sends prompt as an inject to the
// remote agent, then ranges over the SSE stream translating each
// session.Event into a coretui.Event until ev.TurnComplete fires
// (the remote agent's "I'm done with this turn" signal) or ctx is
// cancelled (operator hit Esc or Ctrl+C).
//
// The iterator's last yielded Event always carries the turn's final
// model output (Partial=false) and the cumulative usage if the
// remote emitted any. If the inject fails (network, 4xx) the
// iterator yields exactly one (zero-Event, error) pair and stops.
func (a *Adapter) Run(ctx context.Context, prompt string) iter.Seq2[coretui.Event, error] {
	return func(yield func(coretui.Event, error) bool) {
		// Open the stream FIRST so we don't miss the echo events
		// triggered by our own inject. Pass current lastSeq so a
		// reconnect after Ctrl+C replays from the right cursor.
		a.mu.Lock()
		since := a.lastSeq
		a.mu.Unlock()

		frames, err := a.client.Stream(ctx, a.sessionPath, since)
		if err != nil {
			yield(coretui.Event{}, fmt.Errorf("stream: %w", err))
			return
		}

		if err := a.inject(ctx, prompt); err != nil {
			yield(coretui.Event{}, fmt.Errorf("inject: %w", err))
			return
		}

		for {
			select {
			case <-ctx.Done():
				yield(coretui.Event{}, ctx.Err())
				return

			case frame, ok := <-frames:
				if !ok {
					// Stream closed (network drop, server EOF).
					// Treat as end-of-turn — the caller's ctx-cancel
					// path handles "operator wanted to stop" cleanly.
					return
				}
				a.mu.Lock()
				if frame.Seq > a.lastSeq {
					a.lastSeq = frame.Seq
				}
				a.mu.Unlock()

				// SSE protocol v1.1.0 typed events (status-update,
				// usage-update, inbox, turn-complete, turn-error,
				// capabilities) arrive as frames with Type set and
				// TypedData populated by attachclient. Project them
				// into coretui.Event's push-mode fields and emit.
				// Capabilities is forward-compat — ignored for now,
				// consumed by future RemoteTransport=Auto negotiation.
				if frame.Type != "" && frame.Type != attach.EventAgent {
					if ev, ok := a.consumeTypedFrame(frame); ok {
						if !yield(ev, nil) {
							return
						}
					}
					continue
				}

				if frame.Event == nil {
					continue
				}
				// Drop historical replay: when an Adapter is fresh
				// the broadcaster streams every prior frame before
				// switching to live tail. Events older than
				// connectedAt - replayGrace are NOT for this turn
				// (they were here when we attached) so they don't
				// belong in the iterator's per-turn yield.
				if isReplay(frame.Event.Timestamp, a.connectedAt) {
					continue
				}
				ev := a.projectAgentEvent(frame.Event)
				// Only yield non-empty events so the TUI doesn't see
				// echo frames for the inject itself or other no-op
				// events that don't carry text / tool calls / usage.
				if isEmptyEvent(ev) {
					if isTurnEnd(frame.Event, ev) {
						return
					}
					continue
				}
				if !yield(ev, nil) {
					// Consumer abandoned the iterator (TUI cleanup
					// or programmatic break).
					return
				}
				if isTurnEnd(frame.Event, ev) {
					return
				}
			}
		}
	}
}

// projectAgentEvent translates one raw session.Event into a
// coretui.Event, keeping branched (subagent/subtask) events from
// overwriting a.lastTurn or core-tui's live per-turn footer / context
// gauge (#1203).
func (a *Adapter) projectAgentEvent(raw *session.Event) coretui.Event {
	ev := a.translateStreamEvent(raw)
	if raw.Branch != "" {
		ev.Usage = nil
		ev.CostUSD = 0
		ev.Model = ""
		return ev
	}
	a.applyPricing(&ev)
	if ev.Usage != nil && !ev.Partial {
		a.mu.Lock()
		a.lastTurn = *ev.Usage
		a.mu.Unlock()
	}
	return ev
}

// isTurnEnd decides whether the just-yielded event should close the
// per-turn iterator. Two signals, in order of preference:
//
//  1. session.Event.TurnComplete is the ADK-native end marker — used
//     when the eventlog projection preserves it.
//  2. Heuristic fallback: a final (Partial=false) model-authored event
//     that's neither a tool call nor a tool result. That's the
//     "model spoke and is done" pattern; subsequent injects start a
//     fresh Run() in coretui so we don't need to keep the iterator
//     open. Necessary because core-agent's eventlog projection
//     currently drops TurnComplete on stored events (the flag lives
//     on model.LLMResponse but isn't persisted as a session.Event
//     column the broadcaster re-emits with value=true).
func isTurnEnd(raw *session.Event, ev coretui.Event) bool {
	if raw != nil && raw.Branch != "" {
		return false
	}
	if raw != nil && raw.TurnComplete {
		return true
	}
	if ev.Partial || len(ev.ToolCalls) > 0 || len(ev.ToolResults) > 0 {
		return false
	}
	if raw == nil || raw.Author == "" || raw.Author == "user" {
		return false
	}
	// Final model event with no in-flight tool round-trip → turn done.
	return ev.Text != ""
}

// Events satisfies coretui.LiveAgent (issue #22). Continuously drains
// the remote eventlog and yields every event into the TUI's chat
// view — autonomous turns, subagent activity, MCP-server-triggered
// events, other attached operators' injects, and our own. Unlike
// Run (Pattern A), Events does NOT filter historical replay (the
// operator attached because they want to see what they walked into)
// and does NOT close on turn-end (observer mode is continuous).
//
// When core-tui detects LiveAgent, Run is silently skipped — Inject
// remains the path for operator-typed prompts (already implemented
// on the adapter). The result: same chat, populated end-to-end from
// the remote stream regardless of whether the operator typed.
//
// Reconnect: implementation-internal per the LiveAgent contract.
// When the underlying stream closes (network drop, daemon restart,
// server EOF), Events yields a transient error frame (rendered as
// a RoleError row by core-tui) and reconnects after exponential
// backoff, resuming from the last-seen sequence so history isn't
// re-replayed. The iterator only returns when ctx cancels — so the
// TUI never shows the permanent "Disconnected — Ctrl+C to quit"
// banner unless the operator explicitly tears down.
//
// Backoff: starts at 5s, doubles up to a 30s cap. An operator
// typing a prompt (which calls Inject) signals reconnectKick so
// Events pre-empts its current backoff sleep and tries to
// reconnect immediately — without this, a prompt typed while
// Events is in the 30s sleep would sit silent for up to 30s
// before the operator sees any response.
//
// Prompts: when BindPrompts has wired them, the session's permission
// prompt bridge runs for exactly as long as this call, because this
// call is how core-tui says it is attached to the session. See
// BindPrompts.
func (a *Adapter) Events(ctx context.Context) iter.Seq2[coretui.Event, error] {
	events := a.events(ctx)
	return func(yield func(coretui.Event, error) bool) {
		if stop := a.startPromptBridge(ctx); stop != nil {
			defer stop()
		}
		events(yield)
	}
}

// events is Events' stream: the drain, reconnect and backoff loop.
func (a *Adapter) events(ctx context.Context) iter.Seq2[coretui.Event, error] {
	return func(yield func(coretui.Event, error) bool) {
		const (
			initialBackoff = 5 * time.Second
			maxBackoff     = 30 * time.Second
		)
		backoff := initialBackoff
		firstAttempt := true
		everConnected := false // flips true after the first successful Stream

		for ctx.Err() == nil {
			// First connect uses since=0 so the operator sees the
			// existing history (per the observer-mode design — drop
			// the Run path's replay filter). Reconnects use lastSeq
			// so we don't re-replay everything they already saw.
			since := int64(0)
			if !firstAttempt {
				a.mu.Lock()
				since = a.lastSeq
				a.mu.Unlock()
			}
			firstAttempt = false

			debugf("Events: connecting (since=%d)", since)
			frames, err := a.client.Stream(ctx, a.sessionPath, since)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				debugf("Events: connect failed: %v", err)
				if !yield(coretui.Event{}, fmt.Errorf("stream disconnected: %w — waiting to reconnect", err)) {
					return
				}
				// Surface any inject errors that piled up while we
				// were disconnected so the operator sees them
				// before the backoff sleep, not after.
				if !a.drainInjectErrs(yield) {
					return
				}
				if !a.sleepWithKick(ctx, backoff) {
					return
				}
				if backoff < maxBackoff {
					backoff *= 2
				}
				continue
			}
			debugf("Events: connected; reading frames")
			backoff = initialBackoff // reset on successful connect
			// Surface positive reconnect transitions to the operator.
			// Skip on the very first connect — the operator wasn't
			// disconnected from anything yet, so "✓ reconnected"
			// would be confusing. Yielded as an error frame because
			// the Events iterator's only out-of-band channel for
			// system messages is the error position; core-tui
			// renders it as a system row alongside the matching
			// "stream disconnected" message earlier.
			if everConnected {
				debugf("Events: yielding reconnect notice")
				if !yield(coretui.Event{}, fmt.Errorf("stream reconnected — resuming")) {
					return
				}
			} else {
				debugf("Events: first successful connect (no reconnect notice)")
			}
			everConnected = true

			streamClosed := false
			for !streamClosed {
				select {
				case <-ctx.Done():
					return
				case ierr := <-a.injectErrs:
					// Operator's Inject failed (typically because
					// the daemon is down). Surface it in chat so
					// the operator doesn't think their prompt was
					// accepted silently.
					debugf("Events: surfacing inject error: %v", ierr)
					if !yield(coretui.Event{}, ierr) {
						return
					}
				case frame, ok := <-frames:
					if !ok {
						streamClosed = true
						break
					}
					a.mu.Lock()
					if frame.Seq > a.lastSeq {
						a.lastSeq = frame.Seq
					}
					a.mu.Unlock()
					// SSE protocol v1.1.0 typed events (see Run for the
					// rationale). Observer mode wants the push surface
					// even more than per-turn Run, since it never closes
					// — long-lived attached operators benefit from
					// real-time status / usage / inbox / turn-error
					// without polling.
					if frame.Type != "" && frame.Type != attach.EventAgent {
						if ev, ok := a.consumeTypedFrame(frame); ok {
							debugf("Events: yielding typed %s", frame.Type)
							if !yield(ev, nil) {
								return
							}
						}
						continue
					}
					if frame.Event == nil {
						debugf("Events: frame seq=%d has nil Event (skipped)", frame.Seq)
						continue
					}
					ev := a.projectAgentEvent(frame.Event)
					if isEmptyEvent(ev) {
						debugf("Events: frame seq=%d author=%q empty after translate (skipped)", frame.Seq, frame.Event.Author)
						continue
					}
					debugf("Events: yielding seq=%d author=%q text=%d tools=%d results=%d partial=%v", frame.Seq, frame.Event.Author, len(ev.Text), len(ev.ToolCalls), len(ev.ToolResults), ev.Partial)
					if !yield(ev, nil) {
						return
					}
				}
			}
			// Stream closed mid-flight. Surface as a transient error
			// so the operator sees activity, then reconnect.
			debugf("Events: stream closed; will reconnect")
			// Forget the daemon's protocol until the reconnected
			// stream's capabilities frame re-announces it: the daemon
			// on the other side may have been restarted at a different
			// version, and a stale >= 1.15.0 would offer the deny
			// reason to a daemon that no longer takes it.
			a.mu.Lock()
			a.daemonProtocol = ""
			a.mu.Unlock()
			if !yield(coretui.Event{}, fmt.Errorf("stream disconnected — waiting to reconnect")) {
				return
			}
			if !a.drainInjectErrs(yield) {
				return
			}
			if !a.sleepWithKick(ctx, backoff) {
				return
			}
			if backoff < maxBackoff {
				backoff *= 2
			}
		}
	}
}

// sleepWithKick sleeps for d unless ctx cancels OR an Inject call
// signals reconnectKick. Returns false if ctx cancelled (caller
// should return); true otherwise (caller proceeds to reconnect).
// Operator activity during the sleep — a typed prompt that hit
// reconnectKick — interrupts the sleep so we reconnect immediately.
func (a *Adapter) sleepWithKick(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	case <-a.reconnectKick:
		debugf("Events: reconnect kicked by operator activity")
		return true
	}
}

// drainInjectErrs yields any queued inject errors via yield. Called
// from within the inner stream loop on each iteration AND during
// reconnect backoff — without the second site, inject failures
// queued while the stream is disconnected wait until reconnect
// before becoming visible. Returns false if yield refused (caller
// should return).
func (a *Adapter) drainInjectErrs(yield func(coretui.Event, error) bool) bool {
	for {
		select {
		case ierr := <-a.injectErrs:
			debugf("Events: surfacing inject error (backoff drain): %v", ierr)
			if !yield(coretui.Event{}, ierr) {
				return false
			}
		default:
			return true
		}
	}
}

// Inject satisfies coretui.InjectableAgent. Operator-typed messages
// during a streaming turn route through here when the host opts in
// to MidTurnInjectionMode=InjectIntoCurrent.
//
// Also kicks the Events() reconnect loop so a prompt typed while
// Events is in a backoff sleep doesn't sit silent until the timer
// expires. Non-blocking send — if the channel is full (signal
// already pending) the kick drops cleanly.
//
// On failure (daemon down, network drop), the error is BOTH
// returned to coretui (which today silently swallows it) AND
// pushed onto a.injectErrs so the Events() loop surfaces it as a
// visible RoleError row in the chat. Without that, an operator
// typing into a disconnected TUI sees their textarea accept the
// prompt with no indication anything went wrong.
func (a *Adapter) Inject(message string) error {
	// coretui's InjectableAgent.Inject is sync; the network call
	// here is short (a typed prompt, and the server caps the body at
	// attach.max_inject_bytes, 64 KiB by default). Use context.TODO
	// since coretui doesn't thread a context through this surface.
	err := a.client.Inject(context.TODO(), a.sessionPath, message)
	if err != nil {
		debugf("Inject failed: %v", err)
		// Surface to Events() so the chat shows the failure. Non-
		// blocking — if the channel is full (8 pending errors) we
		// drop the oldest user feedback rather than block Inject.
		select {
		case a.injectErrs <- fmt.Errorf("inject failed: %w", err):
		default:
		}
	} else {
		debugf("Inject ok (%d bytes); kicking reconnect", len(message))
	}
	select {
	case a.reconnectKick <- struct{}{}:
	default:
	}
	return err
}

// WakeRequested implements coretui.WakeRequester: the channel core-tui
// subscribes to at startup, one receive per "the agent wants the
// operator's attention" signal (a background subagent finishing, an
// alert landing, another operator's POST /wake). Each receive renders a
// transient toast.
//
// The signal originates on the daemon, so what arrives here is a `wake`
// SSE frame (attach protocol 1.7.0) rather than an in-process channel
// send — see signalWake and the frame loops in Run/Events. Against a
// pre-1.7.0 daemon no frame ever arrives and the channel simply stays
// quiet, which is the behavior every attached operator has had until
// now; the capability is not gated on the negotiated version because
// core-tui subscribes once at startup, before the capabilities frame
// that would answer the question has been read.
//
// Nil on a zero-value Adapter (New always allocates); core-tui's
// listener handles a nil channel by declining the subscription.
func (a *Adapter) WakeRequested() <-chan struct{} {
	if a == nil {
		return nil
	}
	return a.wakeCh
}

// signalWake delivers one wake to the WakeRequested subscriber.
// Non-blocking: with a wake already pending, or with nobody subscribed
// at all, the signal is dropped rather than parking the SSE read loop
// that carries every other frame. See the wakeCh field comment for why
// dropping is the correct trade here.
func (a *Adapter) signalWake() {
	select {
	case a.wakeCh <- struct{}{}:
		debugf("wake: signalled")
	default:
		debugf("wake: dropped (one already pending or no consumer)")
	}
}

// Interrupt satisfies coretui.RemoteInterrupter — dispatches the
// operator's /interrupt slash to the daemon's POST /sessions/<sid>/
// interrupt endpoint. Without this, /interrupt short-circuits in
// observer mode with "no turn in flight" (the local Run-path gate
// keys off m.cancelTurn, which is always nil for autonomous turns
// streamed via LiveAgent). The daemon-side endpoint returned 200
// during manual repro of the 2026-07-17 runaway list_skills loop;
// this wiring closes the gap so operators can cancel from the TUI.
//
// The passed-in ctx carries coretui's 5s bound — long enough for a
// healthy attach round-trip, short enough that a hung endpoint
// surfaces as an error row instead of a silent stall.
// hold=true (the v1.5.0 default): ESC parks the loop as well as
// killing the turn, so the daemon's wake loop / scheduler /
// auto-continue can't restart the work the operator just stopped. The
// TUI's own send path is Inject, which releases the hold implicitly,
// so an operator who interrupts and then types is never stuck —
// they're steering, which is the whole point.
//
// stopSubagents=false: background subagents keep running. Killing them
// isn't resumable, so it stays an explicit choice (POST
// /agents/{name}/stop, or the flag on a scripted interrupt).
func (a *Adapter) Interrupt(ctx context.Context) error {
	_, err := a.client.Interrupt(ctx, a.sessionPath, true /* hold */, false /* stopSubagents */)
	return err
}

// SessionPath returns the configured attach session path (mostly
// for diagnostics / tests).
func (a *Adapter) SessionPath() string { return a.sessionPath }

// translateEvent projects one session.Event into a coretui.Event.
// Pulls text + function calls + function responses out of the
// event's Content.Parts; pulls usage from the embedded LLMResponse's
// UsageMetadata (Gemini-shaped) with a CustomMetadata["usage"]
// fallback for adapters that route usage through metadata instead.
//
// CostUSD and Model are NOT populated per-event for remote — the
// remote server holds the pricing layer and the model identity;
// they surface through the UsageTracker (/stats) and StatusReporter
// (status header) instead of the per-turn footer.
func translateEvent(ev *session.Event) coretui.Event {
	out := coretui.Event{Partial: ev.Partial}

	if ev.Content != nil {
		var sb strings.Builder
		for _, p := range ev.Content.Parts {
			if p == nil {
				continue
			}
			if p.Text != "" {
				sb.WriteString(p.Text)
			}
			// Tool traffic is read off non-partial events only, matching
			// the local path (internal/coretuievent) and the watchdog
			// (#915). ADK's streaming aggregator emits a streamed call
			// twice — once on the chunk, once on the rebuilt aggregate —
			// under two different synthesized IDs when the args stream
			// incrementally, which defeats core-tui's ID dedup in
			// applyToolCall and paints the row twice, the first time with
			// no args. The aggregate carries every part, so skipping the
			// chunk drops nothing (#926).
			//
			// Today this is belt-and-braces: attach-mode frames come out
			// of the eventlog, and ADK's runner commits only non-partial
			// events to the session service, so a partial never reaches
			// this translation. The guard is here so the two adapters
			// state the same rule rather than one of them relying on an
			// upstream filter.
			if !ev.Partial {
				if p.FunctionCall != nil {
					out.ToolCalls = append(out.ToolCalls, toolCallFromPart(p))
				}
				if p.FunctionResponse != nil {
					out.ToolResults = append(out.ToolResults, toolResultFromPart(p))
				}
			}
		}
		out.Text = sb.String()
	}

	// Prefer the genai UsageMetadata on the embedded LLMResponse —
	// that's where Gemini-provider events carry per-event token
	// counts. Fall back to CustomMetadata["usage"] for adapters that
	// stash usage there (the in-process tracker's pricing layer
	// projects through this shape).
	if u := usageFromGenai(ev.UsageMetadata); u != nil {
		out.Usage = u
	} else if usage, cost, model := usageFromMetadata(ev.CustomMetadata); usage != nil {
		out.Usage = usage
		out.CostUSD = cost
		out.Model = model
	}

	return out
}

// usageFromGenai projects genai's per-event UsageMetadata into a
// coretui.Usage. Returns nil when the metadata is absent or carries
// no token counts (which it does for non-final partials).
func usageFromGenai(meta *genai.GenerateContentResponseUsageMetadata) *coretui.Usage {
	if meta == nil {
		return nil
	}
	in := int(meta.PromptTokenCount)
	out := int(meta.CandidatesTokenCount)
	if in == 0 && out == 0 {
		return nil
	}
	return &coretui.Usage{InputTokens: in, OutputTokens: out}
}

// toolCallFromPart / toolResultFromPart project genai function
// traffic into coretui's shapes. Thin aliases over
// internal/coretuievent, which the in-process TUI shares — the two
// hosts must summarize a tool row identically, and the subagent turn
// log renders through the same pair.
func toolCallFromPart(p *genai.Part) coretui.ToolCall { return coretuievent.ToolCall(p) }

func toolResultFromPart(p *genai.Part) coretui.ToolResult { return coretuievent.ToolResult(p) }

// usageFromMetadata extracts the per-event usage delta (when the
// remote stamped it) into a coretui.Usage plus cost+model. Returns
// (nil, 0, "") when the metadata doesn't carry usage — events with
// no usage have no per-turn footer contribution.
func usageFromMetadata(meta map[string]any) (*coretui.Usage, float64, string) {
	if len(meta) == 0 {
		return nil, 0, ""
	}
	usageRaw, ok := meta["usage"]
	if !ok {
		return nil, 0, ""
	}
	// usage is stored as a JSON-shaped map by core-agent's
	// telemetry layer. Re-marshal+unmarshal is the cheapest way
	// to cope with the map[string]any → typed-struct hop without
	// hand-walking every field.
	raw, err := json.Marshal(usageRaw)
	if err != nil {
		return nil, 0, ""
	}
	var u struct {
		InputTokens  int     `json:"input_tokens"`
		OutputTokens int     `json:"output_tokens"`
		CostUSD      float64 `json:"cost_usd"`
		Model        string  `json:"model"`
	}
	if err := json.Unmarshal(raw, &u); err != nil {
		return nil, 0, ""
	}
	if u.InputTokens == 0 && u.OutputTokens == 0 && u.CostUSD == 0 && u.Model == "" {
		return nil, 0, ""
	}
	return &coretui.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens}, u.CostUSD, u.Model
}

// isEmptyEvent reports whether the event would render as a no-op
// in the TUI. Used to skip frames that don't move the chat forward
// — e.g., the inject's own echo before the model starts speaking.
func isEmptyEvent(ev coretui.Event) bool {
	// A durable failure row (#1258) projects to GuardrailTrip or
	// TurnError and nothing else; it is not empty.
	return ev.Text == "" && len(ev.ToolCalls) == 0 && len(ev.ToolResults) == 0 && ev.Usage == nil &&
		ev.GuardrailTrip == nil && ev.TurnError == nil
}

// isReplay reports whether an event's timestamp marks it as part of
// the broadcaster's historical replay rather than a live event for
// the current Adapter session. Frames stamped before
// (connectedAt - replayGrace) are replay. A zero ts (never set) is
// treated as live — we'd rather show a wrongly-attributed event
// than swallow a real one.
func isReplay(ts, connectedAt time.Time) bool {
	if ts.IsZero() {
		return false
	}
	return ts.Before(connectedAt.Add(-replayGrace))
}
