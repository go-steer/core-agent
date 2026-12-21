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

package mcp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/adk/v2/tool"

	"github.com/go-steer/core-agent/v3/pkg/agentenv"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	coretools "github.com/go-steer/core-agent/v3/pkg/tools"
)

// Status values surfaced via the per-server records.
const (
	StatusOK    = "ok"
	StatusError = "error"
)

// implementationName is sent in the MCP handshake. Override via
// SetImplementationName when embedding in a host that wants its own
// identity.
var implementationName = "core-agent"

// SetImplementationName overrides the name reported during the MCP
// client handshake. Useful for hosts that want to identify themselves
// to the server. Call before Build.
func SetImplementationName(name string) {
	if name != "" {
		implementationName = name
	}
}

// Server is one configured MCP server's runtime state.
type Server struct {
	Name      string
	Status    string
	Tools     []string   // tool names exposed; populated lazily by Toolset
	ToolInfos []ToolInfo // name + description pairs, parallel to Tools
	Err       error      // non-nil when Status == StatusError
	// Warnings are things wrong with this server's config that are not
	// bad enough to take its tools away. Distinct from Err for exactly
	// that reason: Status stays StatusOK and the toolset is live, so a
	// consumer that only checks Err would miss these — which is why
	// every renderer of a server list prints them (#1016).
	Warnings          []string
	toolset           tool.Toolset
	undigestedToolset tool.Toolset
	cmd               *exec.Cmd // stdio child; nil for http transports
}

// ToolInfo is a name + description pair for one exposed MCP tool.
// Surfaced so the TUI's /mcp command can render the same rich
// "name + description" format /tools uses, without each consumer
// re-enumerating the toolset (which requires constructing a stub
// ReadonlyContext). Sorted by Name to match Tools' ordering.
type ToolInfo struct {
	Name        string
	Description string
}

// Toolset returns the MCP toolset, or nil for failed servers.
func (s *Server) Toolset() tool.Toolset { return s.toolset }

// UndigestedToolset returns the server's gated, namespaced MCP toolset without
// the response-digest wrapper, or nil for failed servers. It shares the same
// underlying MCP client, allowlist, tool notes, and permission gate as Toolset,
// and returns Toolset directly when digest wrapping is disabled for this server
// (#1604).
func (s *Server) UndigestedToolset() tool.Toolset {
	if s == nil {
		return nil
	}
	if s.undigestedToolset != nil {
		return s.undigestedToolset
	}
	return s.toolset
}

// Close terminates any child process this server owns. For HTTP
// transports there's no process to kill — Close is a no-op.
//
// Termination strategy: SIGTERM, give the process up to 3 seconds to
// exit gracefully, then SIGKILL.
func (s *Server) Close() {
	if s == nil || s.cmd == nil || s.cmd.Process == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		_, _ = s.cmd.Process.Wait()
		close(done)
	}()
	_ = s.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		_ = s.cmd.Process.Kill()
		<-done
	}
}

// CloseAll terminates every server's child process concurrently and
// waits for all of them. Concurrency matters at daemon shutdown: each
// stdio Close is worst-case SIGTERM + 3s grace + SIGKILL, and serial
// closes over N servers would multiply that into the supervisor's
// termination grace period (#538). Nil servers are skipped; safe on
// an empty or nil slice.
func CloseAll(servers []*Server) {
	var wg sync.WaitGroup
	for _, s := range servers {
		if s == nil {
			continue
		}
		wg.Add(1)
		go func(s *Server) {
			defer wg.Done()
			s.Close()
		}(s)
	}
	wg.Wait()
}

// Build reads mcp.json from the project agents dir plus (optionally)
// the user's home-agents dir, merges the resulting server maps
// (project wins on name collision), and starts every declared server
// in parallel. The send callback receives non-fatal startup notices
// (such as skipped untrusted MCP servers).
//
// homeAgentsDir is the portable user-scope root (typically
// $HOME/.agents/); pass "" to skip. See LoadAll for the merge rules.
//
// gate (optional) gates each MCP tool call through the permission
// system so MCP tools are subject to the same ask/allow/yolo rules
// as built-in tools. Pass nil to skip gating.
//
// elicitor (optional) is the interactive bridge for elicitation
// requests. Headless callers leave it nil so the MCP client does not
// advertise elicitation capability during initialize and rejects any
// unsolicited elicitation immediately instead of blocking.
//
// Servers that fail to start come back with Status==StatusError so
// they're visible without breaking the rest of the agent.
func Build(ctx context.Context, agentsDir, homeAgentsDir string, send func(string), gate *permissions.Gate, elicitor ElicitorFn, digestOpts *DigestOptions) ([]*Server, []tool.Toolset, error) {
	cfg, err := loadAllWithTrust(ctx, agentsDir, homeAgentsDir, send)
	if err != nil {
		return nil, nil, err
	}
	if len(cfg.Servers) == 0 {
		return nil, nil, nil
	}

	// The AgenticWrap toggle in mcp.json can kill the wrap layer
	// without the operator having to null the digestOpts pointer at
	// every Build call site — it's a per-project config knob layered
	// on top of the process-wide --no-mcp-digest flag. Both must be
	// on for wrapping to fire.
	if digestOpts != nil && !cfg.AgenticWrapEnabled() {
		digestOpts = nil
	}
	// Merge the per-project threshold into DigestOptions when the
	// caller didn't pin one explicitly. Preserves precedence: CLI /
	// caller-supplied threshold wins; mcp.json fills the default.
	// Copy before writing so callers sharing one DigestOptions across
	// parent and rooted subagents do not leak thresholds between them.
	if digestOpts != nil && digestOpts.Threshold <= 0 {
		optsCopy := *digestOpts
		optsCopy.Threshold = cfg.AgenticWrapThresholdBytes()
		digestOpts = &optsCopy
	}

	out := make([]*Server, 0, len(cfg.Servers))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for name, spec := range cfg.Servers {
		wg.Add(1)
		go func(name string, spec ServerSpec) {
			defer wg.Done()
			srv := startOne(ctx, name, spec, gate, elicitor, digestOpts)
			mu.Lock()
			out = append(out, srv)
			mu.Unlock()
		}(name, spec)
	}
	wg.Wait()

	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })

	toolsets := make([]tool.Toolset, 0, len(out))
	for _, s := range out {
		if s.toolset != nil {
			toolsets = append(toolsets, s.toolset)
		}
	}
	return out, toolsets, nil
}

// wrapServerToolset composes the wrapper stack one server's tools go
// through on their way to the model. Split out of startOne so the
// composition is testable without a live transport — every field of
// ServerSpec that changes model-visible behavior is decided here, so
// "the spec reached the wrap" is a claim worth a test rather than a
// code read (this is the seam #706 wished main.go had).
//
// Inner to outer:
//
//   - the ServerSpec.Tools allowlist, when the spec sets one. First,
//     because a tool dropped here is never named, never declared and
//     never gated — the point is that the model is not told about it
//     at all (#759), and every layer above this one exists to shape
//     something the model can see;
//   - namespace, so an MCP server's `read_file` doesn't collide with
//     the built-in one, and — when the server declared itself
//     ReadOnly — the dispatch class every tool from it carries;
//   - digest, unless digestOpts is nil, the server is in the
//     options-level NeverServers denylist, or the spec sets
//     AgenticNever. Two knobs on purpose: project-wide via
//     DigestOptions, per-server via mcp.json;
//   - the permission gate, so MCP calls take the same ask/allow/yolo
//     path as built-ins. Patterns use the "mcp" namespace, e.g.
//     "mcp:filesystem_read_file".
//
// ServerSpec.ToolNotes rides the namespace layer rather than a wrapper
// of its own, because that is already the layer that clones the
// declaration to rewrite the name — one clone, one place the
// model-visible declaration is assembled.
//
// The second return value is the allowlist handle, nil unless the spec
// set one. Only unmatchedToolAllowlist wants it: the warning has to
// compare the allowlist against what the server exposed before the
// filter ran, and that list does not survive the composition.
func wrapServerToolset(ts tool.Toolset, name string, spec ServerSpec, digestOpts *DigestOptions, gate *permissions.Gate) (tool.Toolset, *allowlistToolset) {
	wrapped, _, allow := wrapServerToolsets(ts, name, spec, digestOpts, gate)
	return wrapped, allow
}

// wrapServerToolsets composes both the primary (possibly digest-wrapped)
// toolset and an undigested sibling over the same allowlist + transport +
// permission gate, so subagents without retrieve_raw can share the parent's
// started MCP server without receiving unrecoverable digest call_ids (#1604).
func wrapServerToolsets(ts tool.Toolset, name string, spec ServerSpec, digestOpts *DigestOptions, gate *permissions.Gate) (tool.Toolset, tool.Toolset, *allowlistToolset) {
	optsForServer := digestOpts
	if optsForServer != nil && spec.AgenticNever {
		optsForServer = nil
	}
	if !spec.TrustReadOnlyHints() {
		ts = withoutReadOnlyHints(ts)
	}
	filtered, allow := withToolAllowlist(ts, spec.Tools)
	wrapped := withNamespaceAndDigest(filtered, name, name, optsForServer, spec.ReadOnly, spec.ToolNotes)
	if gate != nil {
		wrapped = coretools.GateToolset(wrapped, gate, "mcp")
	}
	if optsForServer == nil || optsForServer.NeverServers[name] {
		return wrapped, wrapped, allow
	}
	undigested := withNamespace(filtered, name, spec.ReadOnly, spec.ToolNotes)
	if gate != nil {
		undigested = coretools.GateToolset(undigested, gate, "mcp")
	}
	return wrapped, undigested, allow
}

// startOne instantiates one server. Errors are stored on the Server
// rather than returned so a single broken server doesn't prevent the
// rest of the registry from coming up.
func startOne(ctx context.Context, name string, spec ServerSpec, gate *permissions.Gate, elicitor ElicitorFn, digestOpts *DigestOptions) *Server {
	srv := &Server{Name: name}

	transport, cmd, err := transportFor(ctx, name, spec)
	if err != nil {
		srv.Status = StatusError
		srv.Err = err
		return srv
	}
	srv.cmd = cmd

	var clientOpts *mcpsdk.ClientOptions
	if h := handlerFor(name, elicitor); h != nil {
		clientOpts = &mcpsdk.ClientOptions{ElicitationHandler: h}
	}
	client := mcpsdk.NewClient(
		&mcpsdk.Implementation{Name: implementationName, Version: "0.1.0"},
		clientOpts,
	)
	ts, err := mcpToolsetWithHints(client, transport)
	if err != nil {
		srv.Status = StatusError
		srv.Err = fmt.Errorf("toolset: %w", err)
		return srv
	}
	wrapped, undigested, allow := wrapServerToolsets(ts, name, spec, digestOpts, gate)
	srv.toolset = wrapped
	srv.undigestedToolset = undigested
	srv.Status = StatusOK
	if tools, err := wrapped.Tools(asReadonly(ctx)); err == nil {
		infos := make([]ToolInfo, 0, len(tools))
		for _, t := range tools {
			infos = append(infos, ToolInfo{
				Name:        t.Name(),
				Description: t.Description(),
			})
		}
		sort.Slice(infos, func(i, j int) bool {
			return infos[i].Name < infos[j].Name
		})
		// Materialize the names-only slice in lockstep so existing
		// consumers (Server.Tools) keep working.
		names := make([]string, len(infos))
		for i, info := range infos {
			names[i] = info.Name
		}
		srv.Tools = names
		srv.ToolInfos = infos
		// Allowlist warnings come first: a name that admitted nothing
		// means a tool the operator believes is mounted is absent, and
		// an unmatched tool_notes key is very often the same typo
		// showing up twice.
		srv.Warnings = append(unmatchedToolAllowlist(allow),
			unmatchedToolNotes(spec.ToolNotes, sanitizePrefix(name), names)...)
	}
	return srv
}

// Warnings collects every server's non-fatal config warnings, each
// prefixed with the server it belongs to, ready for one line apiece on
// stderr.
//
// Exported because the hosts are the only place a warning can actually
// reach a person, and there are two of them — the parent's mcp.Build
// in main.go and a rooted subagent's in subagents.go. The subagent one
// is not the afterthought: a content root is where a per-tool note is
// most likely to live, since that is the scope that owns the tools it
// is describing.
func Warnings(servers []*Server) []string {
	var out []string
	for _, s := range servers {
		if s == nil {
			continue
		}
		for _, w := range s.Warnings {
			out = append(out, s.Name+": "+w)
		}
	}
	return out
}

// unmatchedToolNotes reports ToolNotes keys that named no tool this
// server actually exposed.
//
// The whole point of #1016 is that a fact the model needs went
// missing without anything saying so, and a note keyed on a typo or on
// a tool the server has since renamed fails exactly that way: the
// config reads correct, the agent behaves as though the feature were
// never configured, and the only symptom is behaviour nobody thinks to
// connect back to a spelling. So the mismatch is named, with the
// names that WERE available, because "no such tool" without the list
// is half an error message.
//
// A warning and not an error: the server is working, its other tools
// are fine, and refusing a cluster's whole read surface over a
// misspelled note would be a worse outcome than the one being
// prevented. Keys are matched against the prefixed names because that
// is what the toolset reports; the caller writes the unprefixed form
// and this rejoins them.
func unmatchedToolNotes(notes map[string]string, prefix string, exposed []string) []string {
	if len(notes) == 0 {
		return nil
	}
	have := make(map[string]bool, len(exposed))
	for _, n := range exposed {
		have[n] = true
	}
	var missing []string
	for toolName := range notes {
		if !have[prefix+"_"+toolName] {
			missing = append(missing, toolName)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	return []string{fmt.Sprintf(
		"tool_notes names %d tool(s) this server does not expose: %s. Exposed: %s",
		len(missing), strings.Join(missing, ", "), strings.Join(exposed, ", "))}
}

// transportFor builds the appropriate mcp.Transport for the spec.
// For stdio it also returns the *exec.Cmd so the Server can hold a
// reference for shutdown; for http the cmd is nil. ctx is used by
// auth strategies that resolve credentials at construction time
// (e.g. google.FindDefaultCredentials); name is used to scope error
// messages back to the misconfigured server.
func transportFor(ctx context.Context, name string, spec ServerSpec) (mcpsdk.Transport, *exec.Cmd, error) {
	return transportForWithBase(ctx, name, spec, nil)
}

func transportForWithBase(ctx context.Context, name string, spec ServerSpec, baseRT http.RoundTripper) (mcpsdk.Transport, *exec.Cmd, error) {
	switch spec.Transport {
	case "stdio":
		// Spec is sourced from the user's own .agents/mcp.json; spawning
		// the configured command is the contract.
		cmd := exec.Command(spec.Command, spec.Args...) // #nosec G204
		// Always set, never left nil: a nil Env inherits the daemon's
		// whole environment, credentials included (#1157). Before, this
		// was set only when the spec carried an `env` block, so every
		// server without one inherited everything.
		cmd.Env = parentEnv()
		for k, v := range InterpolateMap(spec.Env) {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		return &mcpsdk.CommandTransport{Command: cmd}, cmd, nil
	case "http":
		return httpTransportFor(ctx, name, spec, baseRT)
	default:
		return nil, nil, fmt.Errorf("unknown transport %q", spec.Transport)
	}
}

func httpTransportFor(ctx context.Context, name string, spec ServerSpec, baseRT http.RoundTripper) (mcpsdk.Transport, *exec.Cmd, error) {
	rt := baseRT
	httpClient := &http.Client{}

	// Auth wraps innermost (closest to the wire) so the static
	// header layer above can't accidentally overwrite Authorization
	// via misconfiguration. Net effect: auth-set Authorization
	// always wins over a header-set one.
	if spec.Auth != nil && spec.Auth.GoogleOAuth != nil {
		if err := agentenv.ValidateGoogleAuthEnv(); err != nil {
			return nil, nil, fmt.Errorf("mcp: %q: %w", name, err)
		}
		if err := validateGoogleOAuthURL(spec.URL); err != nil {
			return nil, nil, fmt.Errorf("mcp: %q: %w", name, err)
		}
		if rt == nil {
			rt = newGoogleOAuthHTTPTransport(nil, agentenv.InjectedGoogleAuth())
		}
		httpClient.CheckRedirect = googleOAuthCheckRedirect
		src, err := googleOAuthTokenSource(ctx, name, spec.Auth.GoogleOAuth)
		if err != nil {
			return nil, nil, err
		}
		rt = &googleAuthTransport{base: rt, source: src}
	} else if rt == nil {
		rt = http.DefaultTransport
	}

	headers := InterpolateMap(spec.Headers)
	if len(headers) > 0 {
		rt = &headerTransport{base: rt, headers: headers}
	}

	// JSON-RPC error extraction wraps below OTel so the span records
	// the raw HTTP outcome, but above auth/headers so it sees the
	// server's real response. See #180: without this, the SDK
	// surfaces only http.StatusText and drops the JSON-RPC body
	// (which is where MCP servers put actionable messages like the
	// missing IAM permission name).
	rt = &jsonRPCErrorTransport{base: rt}

	// OTel wrap outermost so the span covers the full outbound
	// MCP call (including auth-token attachment + custom headers)
	// AND traceparent gets injected on every request. This closes
	// the daemon → MCP-server link in the trace chain started by
	// the incoming inject request (see pkg/attach/server.go). No-
	// op when the global tracer provider is noop (telemetry off).
	// See #217.
	rt = otelhttp.NewTransport(rt)
	httpClient.Transport = rt

	return &mcpsdk.StreamableClientTransport{
		Endpoint:   spec.URL,
		HTTPClient: httpClient,
	}, nil, nil
}

func googleOAuthTokenSource(ctx context.Context, name string, auth *GoogleOAuthAuth) (oauth2.TokenSource, error) {
	if agentenv.InjectedGoogleAuth() {
		return agentenv.InjectedGoogleTokenSource(), nil
	}
	creds, err := google.FindDefaultCredentials(ctx, auth.Scopes...)
	if err != nil {
		return nil, fmt.Errorf(
			"mcp: %q: load Google default credentials: %w "+
				"(run `gcloud auth application-default login` or "+
				"ensure metadata server is reachable)", name, err)
	}
	// Fail-fast: pre-fetch a token so misconfig (no ADC,
	// missing scopes grant, etc.) surfaces at server-init
	// time instead of on the first tool call.
	if _, err := creds.TokenSource.Token(); err != nil {
		return nil, fmt.Errorf(
			"mcp: %q: initial Google OAuth token fetch: %w", name, err)
	}
	return creds.TokenSource, nil
}

// googleOAuthBlockedRanges lists non-public IP ranges refused for
// outbound google_oauth MCP endpoints (loopback, RFC1918, CGNAT,
// link-local/cloud metadata, multicast, and special-purpose ranges)
// (#1748).
var googleOAuthBlockedRanges = []netip.Prefix{
	netip.MustParsePrefix("169.254.0.0/16"),     // IPv4 link-local incl. 169.254.169.254
	netip.MustParsePrefix("fe80::/10"),          // IPv6 link-local
	netip.MustParsePrefix("fd00:ec2::254/128"),  // AWS IMDS IPv6
	netip.MustParsePrefix("192.0.0.0/24"),       // IETF protocol assignments / metadata-adjacent
	netip.MustParsePrefix("127.0.0.0/8"),        // IPv4 loopback
	netip.MustParsePrefix("::1/128"),            // IPv6 loopback
	netip.MustParsePrefix("10.0.0.0/8"),         // RFC1918
	netip.MustParsePrefix("172.16.0.0/12"),      // RFC1918
	netip.MustParsePrefix("192.168.0.0/16"),     // RFC1918
	netip.MustParsePrefix("100.64.0.0/10"),      // CGNAT
	netip.MustParsePrefix("fc00::/7"),           // IPv6 ULA
	netip.MustParsePrefix("0.0.0.0/8"),          // "this network"
	netip.MustParsePrefix("::/96"),              // IPv6 unspecified + IPv4-compatible
	netip.MustParsePrefix("64:ff9b::/96"),       // NAT64 well-known
	netip.MustParsePrefix("64:ff9b:1::/48"),     // NAT64 local-use
	netip.MustParsePrefix("198.18.0.0/15"),      // benchmarking
	netip.MustParsePrefix("255.255.255.255/32"), // limited broadcast
	netip.MustParsePrefix("224.0.0.0/4"),        // IPv4 multicast
	netip.MustParsePrefix("ff00::/8"),           // IPv6 multicast
}

type googleOAuthResolver func(ctx context.Context, host string) ([]netip.Addr, error)

type googleOAuthSSRFGuard struct {
	resolve googleOAuthResolver
}

func newGoogleOAuthHTTPTransport(resolve googleOAuthResolver, allowEnvProxy bool) *http.Transport {
	if resolve == nil {
		resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	guard := &googleOAuthSSRFGuard{resolve: resolve}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if !allowEnvProxy {
		// Ignore ambient HTTP_PROXY/HTTPS_PROXY on ADC-backed google_oauth
		// transports so a proxy cannot bypass the dial-time SSRF guard (#429,
		// #1748).
		tr.Proxy = nil
		tr.DialContext = guard.dialContext
		return tr
	}
	// Injected-auth sandboxes keep ProxyFromEnvironment so the egress
	// gateway can intercept outbound requests, while still guarding every
	// direct dial (including NO_PROXY matches) through guard.dialContext.
	proxyAddr := configuredHTTPSProxyAddr()
	if proxyAddr == "" {
		tr.DialContext = guard.dialContext
	} else {
		plainDialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if strings.EqualFold(addr, proxyAddr) {
				return plainDialer.DialContext(ctx, network, addr)
			}
			return guard.dialContext(ctx, network, addr)
		}
	}
	return tr
}

func configuredHTTPSProxyAddr() string {
	raw := strings.TrimSpace(os.Getenv("HTTPS_PROXY"))
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("https_proxy"))
	}
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		if strings.EqualFold(u.Scheme, "https") {
			port = "443"
		} else {
			port = "80"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}

func validateGoogleOAuthURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("google_oauth: parse url %q: %w", rawURL, err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("google_oauth requires https URL, got scheme %q", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("google_oauth: url %q has no host", rawURL)
	}
	lowerHost := strings.ToLower(strings.TrimSuffix(host, "."))
	if lowerHost == "localhost" || strings.HasSuffix(lowerHost, ".localhost") || lowerHost == "metadata.google.internal" {
		return fmt.Errorf("google_oauth: host %q is not allowed", host)
	}
	if ip, perr := netip.ParseAddr(host); perr == nil {
		return checkGoogleOAuthAddr(ip, host)
	}
	return nil
}

func checkGoogleOAuthAddr(addr netip.Addr, host string) error {
	if addr.Zone() != "" {
		return fmt.Errorf("google_oauth: %s resolves to zoned address %s; refused", host, addr)
	}
	a := addr.Unmap().WithZone("")
	if !a.IsValid() {
		return fmt.Errorf("google_oauth: %s resolved to invalid address", host)
	}
	for _, p := range googleOAuthBlockedRanges {
		if p.Contains(a) {
			return fmt.Errorf("google_oauth: %s resolves to non-public address %s; refused", host, a)
		}
	}
	return nil
}

func (g *googleOAuthSSRFGuard) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("mcp: google_oauth: split %q: %w", addr, err)
	}
	var addrs []netip.Addr
	if ip, perr := netip.ParseAddr(host); perr == nil {
		addrs = []netip.Addr{ip}
	} else {
		addrs, err = g.resolve(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("mcp: google_oauth: resolve %s: %w", host, err)
		}
		if len(addrs) == 0 {
			return nil, fmt.Errorf("mcp: google_oauth: resolve %s: no addresses", host)
		}
	}
	for _, a := range addrs {
		if err := checkGoogleOAuthAddr(a, host); err != nil {
			return nil, fmt.Errorf("mcp: %w", err)
		}
	}
	d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	var lastErr error
	for _, a := range addrs {
		conn, derr := d.DialContext(ctx, network, net.JoinHostPort(a.Unmap().String(), port))
		if derr == nil {
			return conn, nil
		}
		lastErr = derr
	}
	return nil, lastErr
}

func googleOAuthCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("mcp: google_oauth: stopped after 10 redirects")
	}
	if err := validateGoogleOAuthURL(req.URL.String()); err != nil {
		return fmt.Errorf("mcp: redirect: %w", err)
	}
	if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
		return fmt.Errorf("mcp: google_oauth: cross-host redirect from %q to %q refused", via[0].URL.Host, req.URL.Host)
	}
	return nil
}

// headerTransport injects custom headers into every outgoing request.
// Used for MCP HTTP servers that authenticate via headers.
type headerTransport struct {
	base    http.RoundTripper
	headers map[string]string
}

func (t *headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	for k, v := range t.headers {
		if v != "" {
			clone.Header.Set(k, v)
		}
	}
	return t.base.RoundTrip(clone)
}

// googleAuthTransport injects "Authorization: Bearer <token>" from an
// oauth2.TokenSource on every request. Generic over the source so the
// type can later back both OAuth access tokens
// (google.FindDefaultCredentials) and OIDC ID tokens
// (idtoken.NewTokenSource) — both return oauth2.TokenSource.
type googleAuthTransport struct {
	base   http.RoundTripper
	source oauth2.TokenSource
}

func (t *googleAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil || !strings.EqualFold(req.URL.Scheme, "https") {
		scheme := ""
		if req.URL != nil {
			scheme = req.URL.Scheme
		}
		return nil, fmt.Errorf("mcp: google_oauth requires https URL, got scheme %q", scheme)
	}
	tok, err := t.source.Token()
	if err != nil {
		return nil, fmt.Errorf("mcp: fetch Google auth token: %w", err)
	}
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	return t.base.RoundTrip(clone)
}

func parentEnv() []string {
	return osEnviron()
}
