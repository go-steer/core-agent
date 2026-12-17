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

package attach

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/go-steer/core-agent/v3/pkg/auth"
)

// defaultListenAddr is the address the server binds when Options
// leaves both Addr and UnixSocket empty. Loopback-only by design
// (#376): the attach surface can read transcripts, inject messages,
// and answer permission prompts, so the default must not be reachable
// from the network. Binding a non-loopback address requires
// authentication — see NewServer.
const defaultListenAddr = "127.0.0.1:7777"

// Options configures NewServer. Zero value is invalid — Registry is
// required at minimum.
type Options struct {
	// Registry is the SessionRegistry the server consults to resolve
	// URL session IDs to live agents. Required.
	Registry *SessionRegistry

	// PeerRegistry, when non-nil, enables peer-registration endpoints
	// (POST /peers, GET /peers, etc.) — turning this listener into a
	// discovery hub for other agents. Nil means the peer endpoints
	// are not registered and POST /peers returns 404. See
	// docs/archive/peer-registration-design.md.
	PeerRegistry *PeerRegistry

	// Auth controls TLS + bearer + read-only enforcement. Zero value
	// accepts everything (safe only over a Unix socket or other
	// already-trusted transport).
	Auth AuthConfig

	// Addr is the TCP listen address (e.g. "127.0.0.1:7777").
	// Mutually exclusive with UnixSocket. When both Addr and
	// UnixSocket are empty, defaults to defaultListenAddr
	// (loopback-only).
	//
	// Non-loopback addresses (including ":7777", "0.0.0.0:7777",
	// "[::]:7777") require an authentication gate — Auth.BearerToken,
	// mTLS (Auth.ClientCAFile together with TLSCertFile/TLSKeyFile),
	// or MultiSessionEnabled with
	// AllowAnonymous=false — otherwise NewServer refuses to
	// construct the server (#376).
	Addr string

	// UnixSocket is the Unix domain socket path (e.g.
	// "/var/run/core-agent.sock"). Mutually exclusive with Addr.
	// When set, Auth.TLS* and Auth.BearerToken are usually omitted
	// — filesystem permissions on the socket file are the auth.
	UnixSocket string

	// AllowedHosts lists additional hostnames (without port) that a
	// loopback TCP listener accepts in the HTTP Host header (#1358).
	// Loopback addresses (127.0.0.0/8, ::1) and "localhost" are always
	// accepted; any other Host header on a loopback listener is
	// rejected with 421 Misdirected Request to block DNS-rebinding
	// attacks from a browser tab unless the hostname is listed here.
	AllowedHosts []string

	// ShutdownTimeout caps how long Server.Close waits for in-flight
	// SSE clients to drain. Default 5 seconds.
	ShutdownTimeout time.Duration

	// DaemonCtx, when non-nil, is the daemon's lifetime context. Once
	// it is cancelled (SIGTERM has fired, wake loops are exiting) the
	// mutating intake endpoints (POST /inject, POST /wake) return
	// 503 + Retry-After instead of acknowledging messages that would
	// die with the process in an in-memory inbox (#564). Nil disables
	// the gate (embedders and tests that manage their own lifecycle).
	DaemonCtx context.Context

	// AgentCard, when its Description and ExternalURL are both
	// non-empty, enables the unauthenticated discovery endpoint
	// GET /.well-known/agent-card.json. Zero value disables the
	// endpoint (404). See docs/archive/agent-card-design.md.
	AgentCard AgentCardConfig

	// A2A configures inbound A2A v0.3 JSON-RPC 2.0 server exposure on
	// POST /a2a and /.well-known/agent-card.json (#1407). Zero value
	// (Expose=false) leaves POST /a2a unmounted and keeps the Agent Card
	// in its passive discovery shape.
	A2A A2AOptions

	// Authenticator resolves the per-request Caller for the
	// multi-session attach layer. Nil defaults to auth.AnonymousAuth
	// with DefaultCaller as the identity — every request resolves to
	// the same anonymous Caller and downstream code sees a
	// Caller-on-context just like in a multi-session deployment.
	//
	// Whether the resolved Caller is ENFORCED is governed by
	// MultiSessionEnabled below: off (the default) preserves the
	// single-user posture (Callers are resolved and stamped onto
	// eventlog metadata, but every request passes the auth gate); on,
	// session-scoped handlers authorize each action against the
	// session ACL — including pre-resume (#484) — and unauthenticated
	// requests are rejected unless AllowAnonymous. See
	// docs/archive/multi-session-design.md.
	Authenticator auth.Authenticator

	// DefaultCaller is the Caller stamped onto requests when
	// Authenticator is nil, or when the Authenticator returns
	// ErrUnauthenticated while enforcement is off (the single-user
	// posture; see MultiSessionEnabled). Zero value resolves to
	// auth.Anonymous.
	DefaultCaller auth.Caller

	// MultiSessionEnabled turns on per-session ACL enforcement in
	// session-scoped handlers (Authorize against entry.ACL), 401 on
	// unauthenticated requests when AllowAnonymous is false, and the
	// X-Asserted-Caller proxy-header resolution path. Default false
	// preserves single-user behavior end-to-end.
	//
	// Operators set this via config.AttachConfig.MultiSession.Enabled.
	MultiSessionEnabled bool

	// AllowAnonymous, when MultiSessionEnabled is true, lets requests
	// without a valid credential resolve to DefaultCaller rather than
	// returning 401. Dangerous in shared environments — every
	// unauthenticated request becomes the same Caller. Default false
	// (matches the config default).
	AllowAnonymous bool

	// ProxyHeader is the header name a proxy Caller uses to assert
	// the effective identity. Empty defaults to
	// auth.HeaderAssertedCaller ("X-Asserted-Caller"). Honored only
	// when MultiSessionEnabled is true.
	ProxyHeader string

	// AllowNonAdminYolo, when MultiSessionEnabled is true, lets a
	// non-admin session Owner or Writer switch the session's
	// permission mode to "yolo" via POST /sessions/{id}/perms/mode
	// (#1355). Default false requires an Admin identity.
	AllowNonAdminYolo bool

	// AllowNonAdminBash, when MultiSessionEnabled is true, lets a
	// non-admin session Owner or Writer approve a "bash" permission
	// prompt via POST /sessions/{id}/perms/respond or grant a "bash"
	// allow pattern via POST /sessions/{id}/perms/allow (#1355).
	// Default false requires an Admin identity.
	AllowNonAdminBash bool

	// UI, when non-nil, registers a /ui/* route that serves a SPA
	// bundle from the supplied filesystem (typically the
	// internal/webui embedded mast-web release, or a local checkout
	// via os.DirFS for development).
	//
	// The SPA loads same-origin against this listener so the attach
	// API and the UI share auth boundary and TLS cert — no separate
	// listener, no CORS allowlist required.
	//
	// Nil disables the route entirely (the default).
	UI fs.FS

	// SessionFactory, when non-nil, enables the POST /sessions
	// endpoint — operators can create owned sessions on demand
	// instead of being limited to the single startup-time session.
	// The factory is invoked once per POST /sessions request with
	// the request context and the authenticated Caller; it returns
	// a fresh Registrant that the handler then registers via
	// RegisterOwned(ag, caller.Identity) so the session's ACL stamps
	// the creator as Owner.
	//
	// Nil leaves POST /sessions returning 501 — the older
	// single-session deployment model where the daemon constructs
	// exactly one agent at startup.
	//
	// Per docs/archive/multi-session-design.md §"Open questions" #1
	// (resolved 2026-06-12): explicit session-creation API is the
	// preferred pattern; the factory closure lives in cmd-level
	// wiring so the daemon can capture model/gate-template/tools/
	// MCP/eventlog config and synthesize fresh agents under the
	// same configuration.
	SessionFactory SessionFactory

	// Resumer, when non-nil, reconstructs sessions that exist on
	// disk but not in the in-memory registry. Wired by the daemon
	// from compose.BuildSessionResumer; nil leaves the legacy "miss = 404"
	// behavior in place (pre-v2.5 deployments). See
	// docs/archive/session-resume-design.md.
	Resumer SessionResumer

	// CostRateLimit bounds the COST-BEARING endpoints only — the
	// operations that run unbounded model work or construct agents
	// per request: the five slash dispatchers (compact, done, btw,
	// subagent, replan), POST /sessions, and POST .../pricing/refresh.
	// Enforced per middleware-resolved caller identity (token bucket).
	// Read endpoints, /events streams, /inject, /wake, and
	// /perms/respond are never limited.
	//
	// Zero value enables the limiter with defaults (PerMinute 10,
	// Burst 5). Set Disabled to turn enforcement off. See #463.
	CostRateLimit CostRateLimit

	// SessionIdleTimeout, when > 0, enables the background sweep
	// that evicts in-memory Entries idle longer than this duration.
	// Evicted sessions remain resumable via the Resumer — eviction
	// is memory-only, not delete-from-disk. Zero (the default)
	// disables the sweep: sessions stay in memory until the daemon
	// stops. See docs/archive/session-resume-design.md §"Lifecycle
	// primitive".
	SessionIdleTimeout time.Duration

	// HealthChecks are the subsystem probes run on every
	// GET /healthz (#946), which is served ahead of the auth
	// middleware and is therefore reachable by an unauthenticated
	// caller such as kubelet.
	//
	// Empty (the default) still serves the endpoint, reporting only
	// {"ok":true} — the same thing a tcpSocket probe proves, and no
	// more. Every registered check makes the probe strictly more
	// informative than TCP; a check that cannot fail makes it a green
	// light that measures nothing, so do not register one.
	//
	// Each check's Name is echoed verbatim in the unauthenticated
	// response body: see HealthCheck.
	HealthChecks []HealthCheck

	// HealthLog receives one line per health *transition* (a check
	// starting to fail, or recovering). The response body withholds
	// error text because the caller is unauthenticated; this is where
	// the detail goes instead. Nil defaults to os.Stderr, matching
	// where the daemon writes its other operational lines.
	HealthLog io.Writer

	// MonitorAck, when non-nil, enables POST /monitor-ack (#1406).
	// When nil, POST /monitor-ack returns 404.
	MonitorAck MonitorAckHandler

	// MaxInjectBytes caps the request body of POST /inject and
	// POST /resume, in bytes (#1676). A larger body is refused with
	// 400 "request body too large (max N bytes)". Zero means
	// DefaultMaxInjectBytes (64 KiB); negative or above
	// MaxInjectBytesCeiling (128 KiB) is a NewServer error.
	// POST /wake keeps its own fixed 8 KiB cap.
	//
	// Operators set this via config.AttachConfig.MaxInjectBytes.
	MaxInjectBytes int64
}

// Authenticated reports whether these Options put any credential gate
// in front of the listener — the same predicate NewServer's #376
// non-loopback policy uses. Exported so a host that knows more than this
// package does can apply a stricter policy with the same definition of
// "authenticated": cmd/core-agent refuses a token-less local listener
// when the agent has a shell running as the listener's own user (#1201),
// because loopback and socket-file permissions stop other users, not
// that one.
func (o Options) Authenticated() bool { return listenerAuthenticated(o) }

// listenerAuthenticated reports whether the configured Options put
// any credential gate in front of the TCP listener: a bearer token,
// mTLS client-cert verification, or multi-session auth with anonymous
// fallback disabled (which 401s every request lacking a valid
// credential). Used by the #376 bind policy.
func listenerAuthenticated(opts Options) bool {
	if opts.Auth.BearerToken != "" {
		return true
	}
	if opts.Auth.mtlsEnforced() {
		return true
	}
	return opts.MultiSessionEnabled && !opts.AllowAnonymous
}

// isLoopbackAddr reports whether a TCP listen address binds only a
// loopback interface. Conservative by design: an empty host (":7777"),
// the wildcards "0.0.0.0" / "::", and any hostname other than
// "localhost" all count as NON-loopback — when in doubt, treat the
// bind as network-reachable so the #376 policy errs toward refusing.
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// SessionFactory constructs a fresh Registrant for the POST /sessions
// endpoint. Implementations capture the daemon-wide config (model,
// tools, MCP toolsets, eventlog handle, instruction roots) in a
// closure and synthesize a new *agent.Agent (or any other Registrant)
// per call.
//
// caller is the authenticated identity that triggered the creation;
// the handler stamps this as the new session's ACL Owner via
// RegisterOwnedWithCancel, so the factory itself does NOT need to
// call Register / RegisterOwned. (That separation keeps the auth
// concerns in the handler and the construction concerns in the
// factory.)
//
// The returned CancelFunc (may be nil) is stored on the resulting
// Entry and invoked when the registry evicts the session (idle
// sweep or explicit Unregister). Typically it cancels the ctx
// driving the per-session wake loop so background work exits
// cleanly instead of leaking past the session's lifetime.
//
// ctx is the request context; honor cancellation if the factory does
// any IO (e.g., loading per-caller instructions).
type SessionFactory func(ctx context.Context, caller auth.Caller) (Registrant, context.CancelFunc, error)

// Server hosts the attach-mode HTTP endpoints. Construct via
// NewServer; start via ListenAndServe; stop via Close.
type Server struct {
	opts Options
	pool *broadcasterPool
	h    *handlers // retained so Close can wake non-pool streams (/perms/stream) via h.closing (#488)
	mux  *http.ServeMux
	srv  *http.Server

	// public holds the exact paths served ahead of the auth
	// middleware, keyed by path. See publicBypass.
	public map[string]http.Handler

	mu       sync.Mutex
	listener net.Listener
	closed   bool

	// sweepCancel stops the SessionIdleTimeout sweep goroutine
	// (started by Bind) when the server closes. Nil when
	// SessionIdleTimeout <= 0 (sweep not started).
	sweepCancel context.CancelFunc
	// sweepWG joins the sweep goroutine on Close — cancellation is
	// only observed between ticks, and an in-flight EvictBefore's
	// evict hook may be Closing a broadcaster (#486/#424).
	sweepWG sync.WaitGroup
}

// NewServer builds a Server. Validates Options; returns an error for
// invalid combinations (both/neither of Addr/UnixSocket; missing
// registry; TLS material mismatch).
func NewServer(opts Options) (*Server, error) {
	if opts.Registry == nil {
		return nil, errors.New("attach: Server: Options.Registry is required")
	}
	if opts.Addr != "" && opts.UnixSocket != "" {
		return nil, errors.New("attach: Server: Options.Addr and Options.UnixSocket are mutually exclusive")
	}
	if opts.Addr == "" && opts.UnixSocket == "" {
		// Default bind is loopback-only (#376). Pre-v2.8 this was a
		// hard error; defaulting to a safe local address matches the
		// documented "local operator surface" posture without opening
		// anything to the network.
		opts.Addr = defaultListenAddr
	}
	if opts.ShutdownTimeout == 0 {
		opts.ShutdownTimeout = 5 * time.Second
	}
	if opts.MaxInjectBytes < 0 || opts.MaxInjectBytes > MaxInjectBytesCeiling {
		return nil, fmt.Errorf("attach: Server: Options.MaxInjectBytes=%d must be between 0 and %d (0 = default %d)", opts.MaxInjectBytes, MaxInjectBytesCeiling, DefaultMaxInjectBytes)
	}
	if opts.MaxInjectBytes == 0 {
		opts.MaxInjectBytes = DefaultMaxInjectBytes
	}
	// Validate TLS material early so misconfig fails before we
	// touch the network.
	if _, err := opts.Auth.LoadTLSConfig(); err != nil {
		return nil, err
	}
	// Validate the card config early — half-populated configs are a
	// startup error, not a silent 404 at first registry fetch.
	if err := opts.AgentCard.Validate(); err != nil {
		return nil, err
	}
	// Refuse to expose an unauthenticated listener beyond loopback
	// (#376). Without any credential gate, every endpoint — transcript
	// reads via /events, message injection via /inject, permission
	// approvals via /perms/respond — would be driveable by any host
	// that can reach the port. mTLS (ClientCAFile) and enforced
	// multi-session authentication count as credential gates alongside
	// the bearer token.
	if opts.Addr != "" && !isLoopbackAddr(opts.Addr) && !listenerAuthenticated(opts) {
		return nil, fmt.Errorf("attach: Server: refusing to bind non-loopback address %q without authentication: "+
			"any host that can reach this port could read transcripts (/events), inject messages (/inject), and "+
			"answer permission prompts (/perms/respond). Set an attach token (--attach-token=<ENVVAR> / "+
			"Options.Auth.BearerToken), enable mTLS or enforced multi-session auth, or bind a loopback address "+
			"(e.g. %s)", opts.Addr, defaultListenAddr)
	}
	pool := newBroadcasterPool()
	// Stamp the v1.4.0 capabilities builder onto the pool BEFORE the
	// first For() hit so every broadcaster gets it. The builder
	// captures Options-derived state (multi_session, cross_daemon,
	// agent card) once here; per-request state (caller_id) is
	// resolved on each Subscribe.
	pool.SetCapabilitiesBuilder(capabilitiesBuilder(opts))
	// Idle-evicting a session must also retire its broadcaster
	// (#486): the pool keys by triple, so after evict + lazy resume
	// pool.For would hand the resumed Entry the OLD broadcaster —
	// snapshots and the typed-event emitter bound to the dead agent,
	// and a pump whose touch() keeps refreshing the stale entry so
	// the resumed session looks idle to the sweep while actively
	// streaming. Closing here hangs up the evicted session's SSE
	// clients (EOF → they reconnect and trigger the resume path).
	// Retire is identity-checked (by hook time the session may
	// already be resumed with a fresh broadcaster under the same
	// triple, which must not be torn down) and accounted in the
	// pool's retiring group, so pool.Close fences an in-flight
	// hook before the eventlog can be closed (#424 contract).
	opts.Registry.SetEvictHook(func(e *Entry) {
		pool.Retire(e)
	})
	mux := http.NewServeMux()
	h := newHandlers(opts.Registry, pool)
	h.daemonCtx = opts.DaemonCtx
	h.enforceACL = opts.MultiSessionEnabled
	h.allowNonAdminYolo = opts.AllowNonAdminYolo
	h.allowNonAdminBash = opts.AllowNonAdminBash
	h.factory = opts.SessionFactory
	h.monitorAck = opts.MonitorAck
	h.injectMaxBytes = opts.MaxInjectBytes
	// Per-caller cost limiter (#463). nil when Disabled — handlers
	// skip enforcement entirely on a nil limiter.
	h.costLimit = newCostRateLimiter(opts.CostRateLimit)
	if opts.Resumer != nil {
		opts.Registry.WithResumer(opts.Resumer)
	}
	if err := mountA2A(&opts, mux, h); err != nil {
		return nil, err
	}
	h.register(mux)
	if opts.PeerRegistry != nil {
		// requireAuth mirrors the session handlers' enforceACL: with
		// multi-session on, peer registration/listing/deregistration
		// demand a real caller identity; single-user mode keeps the
		// transport token as the only gate (#384).
		ph := newPeerHandlers(opts.PeerRegistry, opts.MultiSessionEnabled, opts.DefaultCaller.Identity)
		ph.register(mux)
	}
	if opts.UI != nil {
		// Strip the /ui prefix so the embedded SPA's relative paths
		// resolve against the asset root rather than /ui/index.html.
		mux.Handle("/ui/", http.StripPrefix("/ui", uiHandler(opts.UI)))
		// Redirect /ui (no trailing slash) to /ui/ so the SPA's
		// relative asset URLs work from either landing path.
		mux.HandleFunc("/ui", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/ui/", http.StatusMovedPermanently)
		})
	}
	// Routes served ahead of the auth middleware. Both are public by
	// design and for the same reason: a credential gate on them
	// defeats the only thing they exist to do.
	public := map[string]http.Handler{}
	if opts.AgentCard.Enabled() {
		public[agentCardPath] = agentCardHandler(opts.AgentCard, opts.Registry, opts.Auth)
	}
	healthLog := opts.HealthLog
	if healthLog == nil {
		healthLog = os.Stderr
	}
	public[HealthzPath] = healthzHandler(opts.HealthChecks, newHealthLogger(healthLog))

	return &Server{
		opts:   opts,
		pool:   pool,
		h:      h,
		mux:    mux,
		public: public,
	}, nil
}

// ListenAndServe binds the listener and serves until Close or a fatal
// error. Blocks until the server stops. Returns nil on clean shutdown,
// the underlying error otherwise.
//
// Equivalent to Bind followed by Serve. Callers that need to surface
// bind failures synchronously (e.g., to fail-fast on port-in-use
// instead of degrading) should call Bind directly in the main goroutine
// and Serve in a background goroutine.
func (s *Server) ListenAndServe() error {
	if err := s.Bind(); err != nil {
		return err
	}
	return s.Serve()
}

// Bind binds the listener and prepares TLS / http.Server state. Returns
// any bind error synchronously so callers can fail-fast (the original
// ListenAndServe path lost bind errors when run inside a background
// goroutine — operators who started a second daemon with the port
// already held silently fell through to REPL mode talking to the wrong
// process). Safe to call exactly once per Server.
func (s *Server) Bind() error {
	ln, err := s.listen()
	if err != nil {
		return err
	}

	tlsCfg, err := s.opts.Auth.LoadTLSConfig()
	if err != nil {
		_ = ln.Close()
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		_ = ln.Close()
		return errors.New("attach: Server: already closed")
	}
	if s.listener != nil {
		_ = ln.Close()
		return errors.New("attach: Server: already bound")
	}
	s.listener = ln
	// Tokenless loopback is allowed (local-dev posture) but never
	// silent (#376): any process on this machine can read transcripts,
	// drive the agent, and answer permission prompts.
	if s.opts.Addr != "" && !listenerAuthenticated(s.opts) {
		log.Printf("attach: WARNING: listener on %s has NO authentication (no attach token, no mTLS, no enforced "+
			"multi-session auth). Any local process can read transcripts (/events), inject messages (/inject), and "+
			"answer permission prompts (/perms/respond). Set --attach-token=<ENVVAR> (Options.Auth.BearerToken) to "+
			"require a bearer token.", ln.Addr())
	}
	// Middleware order: transport-level auth (TLS handshake + bearer
	// token check in AuthConfig.Middleware) gates first, then the
	// per-caller Authenticator resolves identity onto the request
	// context for handlers to read via auth.CallerFromContext.
	mcfg := callerMiddlewareConfig{
		authenticator:         s.opts.Authenticator,
		fallback:              s.opts.DefaultCaller,
		enforceAuthentication: s.opts.MultiSessionEnabled && !s.opts.AllowAnonymous,
		proxyHeader:           s.opts.ProxyHeader,
		// Auth.Middleware (below) 401s any request lacking the
		// transport bearer token before the caller middleware runs,
		// so with a token configured, "bearer" is a server-verified
		// auth source for every request that gets through.
		transportBearerConfigured: s.opts.Auth.BearerToken != "",
	}
	// browserWriteGuard sits between the caller middleware and the
	// mux: every state-changing route (sessions, perms, slash, peers)
	// gets the anti-CSRF Origin + Content-Type checks (#383)
	// regardless of token/auth mode.
	//
	// When bound to a loopback TCP address, loopbackHostGuard also
	// validates r.Host on every request (both reads and writes) to
	// block DNS-rebinding attacks from a browser tab (#1358).
	loopbackTCP := s.opts.Addr != "" && isLoopbackAddr(s.opts.Addr)
	handler := callerMiddlewareWithConfig(mcfg, browserWriteGuardWithHosts(loopbackTCP, s.opts.AllowedHosts, s.mux))
	innerHandler := publicBypass(s.public, s.opts.Auth.Middleware(handler))
	if loopbackTCP {
		innerHandler = loopbackHostGuard(s.opts.AllowedHosts, innerHandler)
	}
	// Wrap the outermost handler with OTel HTTP instrumentation. This
	// extracts W3C traceparent from incoming requests (set by the
	// watcher's otelhttp-wrapped client per #217) and starts a server
	// span whose context propagates through the middleware chain +
	// into the handler goroutine — so downstream tool-call / MCP /
	// Vertex spans nest under the caller's trace. When telemetry is
	// off (no global tracer provider), the wrapper is a no-op.
	//
	// SpanNameFormatter uses the route's method+path pattern for
	// grep-friendly span names in the collector (e.g. "POST /inject").
	tracedHandler := otelhttp.NewHandler(
		innerHandler,
		"daemon.attach",
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			return r.Method + " " + r.URL.Path
		}),
		// Skip tracing on the polling read endpoints — the remote TUI
		// hits /status + /usage every ~1-2s for status-bar rendering,
		// producing 30+ spans/min of pure noise. Same for the other
		// hydration reads that back /tools /mcp /pricing /perms /memory
		// /skills /context /agents slash commands. Traces stay meaningful
		// for the write path (/inject, /wake, /interrupt, /slash/*) and
		// SSE stream (/events, /perms/stream) — anything that actually
		// exercises the agent loop. Kept as a Filter (not a sampler
		// ratio) so operator writes never accidentally drop out.
		otelhttp.WithFilter(shouldTraceRequest),
	)
	s.srv = &http.Server{
		Handler:           tracedHandler,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 10 * time.Second,
		// Streaming endpoints have no useful write timeout — SSE
		// connections live for minutes/hours. Don't set one.
	}
	// Start the idle-session sweep once the listener is bound.
	// Zero timeout disables — matches the "0s = keep everything
	// in memory forever" config contract. Sweep exits when
	// sweepCancel fires (called from Close). The WaitGroup lets
	// Close JOIN the goroutine, not just signal it: cancellation is
	// only observed between sweep ticks, so a sweep mid-EvictBefore
	// — evict hook Closing a broadcaster included — must be waited
	// out before the pool (and then the caller's eventlog handle)
	// is torn down (#424 quiescence, #486).
	if s.opts.SessionIdleTimeout > 0 {
		sweepCtx, cancel := context.WithCancel(context.Background())
		s.sweepCancel = cancel
		s.sweepWG.Add(1)
		go func() {
			defer s.sweepWG.Done()
			s.opts.Registry.SweepIdle(sweepCtx, s.opts.SessionIdleTimeout)
		}()
	}
	return nil
}

// agentCardPath is the A2A well-known discovery document.
const agentCardPath = "/.well-known/agent-card.json"

// publicBypass routes an exact set of paths straight to their
// (unauthenticated) handlers, falling through to the auth-protected
// mux for everything else.
//
// Two routes use it, for the same structural reason. The agent card is
// a public discovery document by A2A convention — auth on the card
// defeats discovery. /healthz is a readiness probe — auth on it defeats
// the probe, which is exactly the failure the endpoint exists to undo:
// an HTTP readiness probe that sends no credentials, gets a 401, and
// is read by kubelet as "not ready" while the daemon is perfectly fine
// (#946).
//
// Both are *exempted from* the middleware rather than special-cased
// inside it. The distinction is the point: a path listed here provably
// never reaches auth code, so "is /healthz accidentally authenticated
// in some configuration?" is answered by reading one map instead of
// auditing every branch of the middleware chain. It also means these
// handlers get no caller identity, no ACL enforcement and no CSRF
// guard, which is why the map takes exact paths only — no prefixes, no
// patterns, nothing that could be widened by a crafted URL.
//
// When the card is disabled the map simply does not contain its path,
// and /.well-known/agent-card.json 404s from the mux as expected.
// pollingReadRe matches the read endpoints the remote TUI polls every
// 1-2s for status-bar rendering. Filter used by otelhttp.WithFilter to
// suppress span creation on these paths — otherwise Cloud Trace fills
// with per-poll spans (30+/min) that drown the actually interesting
// tool-call and inject traces. Deliberately narrow: only GETs, only
// the hydration reads. Write paths (/inject, /wake, /interrupt,
// /slash/*), SSE streams (/events, /perms/stream), and admin ops
// (DELETE /sessions) all continue to trace.
//
// Four alternations:
//   - `/healthz` — kubelet re-probes on a fixed period for the life of
//     the pod, so this is the highest-volume path on the listener and
//     the least interesting: a span per readiness probe is pure
//     billing. The transition log (newHealthLogger) is where a probe
//     failure actually surfaces.
//   - `/sessions` bare — the session-picker enumeration hit on every
//     TUI startup + on every fleet-view refresh.
//   - `/peers` bare — analogous peer enumeration for the multi-daemon
//     picker; polled at the same cadence.
//   - `/sessions/{app?}/{sid}/{leaf}` — the per-session hydration reads
//     the status bar polls every 1-2s.
var pollingReadRe = regexp.MustCompile(
	`^/healthz$` +
		`|^/sessions$` +
		`|^/peers$` +
		`|^/sessions/(?:[^/]+/)?[^/]+/(?:status|usage|tools|agents|context|memory|skills|mcp|pricing|perms)$`,
)

func shouldTraceRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return true
	}
	return !pollingReadRe.MatchString(r.URL.Path)
}

func publicBypass(public map[string]http.Handler, protected http.Handler) http.Handler {
	if len(public) == 0 {
		return protected
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h, ok := public[r.URL.Path]; ok {
			h.ServeHTTP(w, r)
			return
		}
		protected.ServeHTTP(w, r)
	})
}

// Serve serves on the already-bound listener. Bind must have been
// called first. Blocks until the server stops. Returns nil on clean
// shutdown, the underlying error otherwise.
func (s *Server) Serve() error {
	s.mu.Lock()
	ln := s.listener
	srv := s.srv
	s.mu.Unlock()

	if ln == nil || srv == nil {
		return errors.New("attach: Server: Serve called before Bind")
	}
	tlsCfg := srv.TLSConfig

	var err error
	if tlsCfg != nil {
		// ServeTLS with empty cert/key uses TLSConfig.Certificates
		// already populated by LoadTLSConfig.
		err = srv.ServeTLS(ln, "", "")
	} else {
		err = srv.Serve(ln)
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// listen builds the net.Listener per the configured Addr / UnixSocket.
// Unix sockets are removed first if a stale file exists (typical
// after a crash).
func (s *Server) listen() (net.Listener, error) {
	if s.opts.UnixSocket != "" {
		// Best-effort remove of a stale socket file. If the listener
		// at the other end is alive, the subsequent Listen will fail
		// with "address in use", which is the right error.
		_ = os.Remove(s.opts.UnixSocket)
		ln, err := net.Listen("unix", s.opts.UnixSocket)
		if err != nil {
			return nil, fmt.Errorf("attach: listen unix %q: %w", s.opts.UnixSocket, err)
		}
		// Restrict the socket to the owner by default — local-dev
		// convenience implies "only this user". Operators wanting
		// group access can chmod the socket post-listen.
		if err := os.Chmod(s.opts.UnixSocket, 0o600); err != nil {
			_ = ln.Close()
			return nil, fmt.Errorf("attach: chmod unix socket: %w", err)
		}
		return ln, nil
	}
	ln, err := net.Listen("tcp", s.opts.Addr)
	if err != nil {
		return nil, fmt.Errorf("attach: listen tcp %q: %w", s.opts.Addr, err)
	}
	return ln, nil
}

// Close stops the server: joins the idle sweep, tears down the
// broadcaster pool (hanging up SSE streams so they can't hold
// shutdown hostage), then waits up to Options.ShutdownTimeout for
// the remaining in-flight requests to drain. Idempotent.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	srv := s.srv
	sweepCancel := s.sweepCancel
	s.mu.Unlock()

	// Stop the idle sweep before shutdown so it doesn't try to
	// evict during teardown — and JOIN it: cancellation is only
	// observed between ticks, so a sweep mid-EvictBefore (its evict
	// hook possibly Closing a broadcaster) would otherwise still be
	// running when the caller closes the eventlog handle right after
	// this returns (#424, #486).
	if sweepCancel != nil {
		sweepCancel()
	}
	s.sweepWG.Wait()
	if srv == nil {
		return nil
	}
	// Wake the non-pool streaming handlers (/perms/stream) so they
	// exit before Shutdown starts draining — they select on this
	// alongside their request context (#488).
	close(s.h.closing)
	// Pool BEFORE Shutdown (#488): SSE handlers block ranging their
	// subscriber channel, which only closes when the broadcaster
	// does — with the old Shutdown-first order, a single attached
	// client meant Shutdown could never drain and every daemon stop
	// burned the full ShutdownTimeout. Closing the pool first hangs
	// up the streams (clients see EOF and reconnect elsewhere), so
	// Shutdown then drains the remaining short-lived requests
	// promptly. A request that reaches pool.For after this sees a
	// clean "shutting down" error instead of the old post-timeout
	// nil-map panic window.
	s.pool.Close()
	ctx, cancel := context.WithTimeout(context.Background(), s.opts.ShutdownTimeout)
	defer cancel()
	return srv.Shutdown(ctx)
}

// Addr returns the actual listener address the server bound to. Useful
// for tests that use Addr=":0" to get an ephemeral port. Returns empty
// before ListenAndServe runs.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// TLSEnabled reports whether the server is running with TLS (HTTPS
// endpoints) or plaintext (HTTP). Helpful for log lines / debugging.
func (s *Server) TLSEnabled() bool {
	_, _ = s.opts.Auth.LoadTLSConfig() // validate already-passed config
	return s.opts.Auth.TLSCertFile != ""
}
