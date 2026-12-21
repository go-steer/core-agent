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
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
	adkagent "google.golang.org/adk/v2/agent"

	"github.com/go-steer/core-agent/v3/pkg/agentenv"
	"github.com/go-steer/core-agent/v3/pkg/childenv"
	"github.com/go-steer/core-agent/v3/pkg/digest"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	coretools "github.com/go-steer/core-agent/v3/pkg/tools"
)

func TestServer_Close_NilSafe(t *testing.T) {
	t.Parallel()
	(*Server)(nil).Close()
	(&Server{}).Close()
	(&Server{cmd: exec.Command("/bin/true")}).Close()
}

// stubTokenSource is a minimal oauth2.TokenSource for testing.
type stubTokenSource struct {
	token *oauth2.Token
	err   error
}

func (s *stubTokenSource) Token() (*oauth2.Token, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.token, nil
}

// captureTransport records the last request seen and reports whether
// it was called at all. Useful for asserting both the request shape
// and whether an upstream RoundTripper short-circuited.
type captureTransport struct {
	called bool
	req    *http.Request
}

func (c *captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.called = true
	c.req = req
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader("")),
		Header:     http.Header{},
	}, nil
}

func TestGoogleAuthTransport_SetsAuthorizationHeader(t *testing.T) {
	t.Parallel()
	base := &captureTransport{}
	rt := &googleAuthTransport{
		base:   base,
		source: &stubTokenSource{token: &oauth2.Token{AccessToken: "test-token"}},
	}
	req, _ := http.NewRequest(http.MethodPost, "https://example.invalid/mcp", nil)
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if !base.called {
		t.Fatal("base RoundTripper was not called")
	}
	if got, want := base.req.Header.Get("Authorization"), "Bearer test-token"; got != want {
		t.Errorf("Authorization header: got %q want %q", got, want)
	}
}

func TestGoogleAuthTransport_TokenErrorShortCircuits(t *testing.T) {
	t.Parallel()
	base := &captureTransport{}
	sentinel := errors.New("synthetic-token-error")
	rt := &googleAuthTransport{
		base:   base,
		source: &stubTokenSource{err: sentinel},
	}
	req, _ := http.NewRequest(http.MethodPost, "https://example.invalid/mcp", nil)
	_, err := rt.RoundTrip(req)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, sentinel) {
		t.Errorf("error chain should wrap sentinel: got %v", err)
	}
	if base.called {
		t.Error("base RoundTripper must not be called when token fetch fails")
	}
}

func TestRoundTripperChain_AuthWinsOverStaticAuthorization(t *testing.T) {
	t.Parallel()
	// Wire the same composition transportFor builds: OAuth innermost,
	// headers outermost. The static headers map intentionally tries to
	// set Authorization (a misconfiguration); OAuth should overwrite it,
	// while a non-conflicting X-Custom header passes through.
	base := &captureTransport{}
	authRT := &googleAuthTransport{
		base:   base,
		source: &stubTokenSource{token: &oauth2.Token{AccessToken: "oauth-wins"}},
	}
	chain := &headerTransport{
		base: authRT,
		headers: map[string]string{
			"Authorization": "Bearer should-be-overwritten",
			"X-Custom":      "preserved",
		},
	}
	req, _ := http.NewRequest(http.MethodPost, "https://example.invalid/mcp", nil)
	if _, err := chain.RoundTrip(req); err != nil {
		t.Fatalf("chain.RoundTrip: %v", err)
	}
	if got, want := base.req.Header.Get("Authorization"), "Bearer oauth-wins"; got != want {
		t.Errorf("OAuth must win over static Authorization: got %q want %q", got, want)
	}
	if got, want := base.req.Header.Get("X-Custom"), "preserved"; got != want {
		t.Errorf("non-conflicting static header should pass through: got %q want %q", got, want)
	}
}

func TestCloseAll_ClosesConcurrentlyAndTolerateNils(t *testing.T) {
	t.Parallel()
	var servers []*Server
	for i := 0; i < 3; i++ {
		cmd := exec.Command("/bin/sh", "-c", "sleep 60")
		if err := cmd.Start(); err != nil {
			t.Skipf("can't spawn child: %v", err)
		}
		// Reap on any exit path (including the Skipf above on a later
		// iteration); double-kill after CloseAll is a harmless error.
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		servers = append(servers, &Server{cmd: cmd})
	}
	// Nil entry and HTTP-transport server (no cmd) must be tolerated.
	servers = append(servers, nil, &Server{})

	done := make(chan struct{})
	go func() {
		CloseAll(servers)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		for _, s := range servers {
			if s != nil && s.cmd != nil && s.cmd.Process != nil {
				_ = s.cmd.Process.Kill()
			}
		}
		t.Fatal("CloseAll did not return within 5s (children should terminate on SIGTERM well before the 3s per-server grace)")
	}
}

func TestServer_Close_ReapsStartedProcess(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("/bin/sh", "-c", "sleep 60")
	if err := cmd.Start(); err != nil {
		t.Skipf("can't spawn child: %v", err)
	}
	srv := &Server{cmd: cmd}

	done := make(chan struct{})
	go func() {
		srv.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("Server.Close did not return within 5s")
	}
}

// TestTransportFor_InjectedGoogleAuthSendsPlaceholder verifies that
// CORE_AGENT_GOOGLE_AUTH=injected skips google.FindDefaultCredentials
// and attaches "Authorization: Bearer placeholder" on HTTP MCP servers
// configured with auth.google_oauth. Not parallel: t.Setenv.
func TestTransportFor_InjectedGoogleAuthSendsPlaceholder(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", t.TempDir()+"/missing.json")
	t.Setenv(agentenv.EnvGoogleAuth, agentenv.GoogleAuthInjected)

	base := &captureTransport{}
	const endpoint = "https://container.googleapis.com/mcp"
	tr, _, err := transportForWithBase(context.Background(), "gke", ServerSpec{
		Transport: "http",
		URL:       endpoint,
		Auth: &AuthSpec{
			GoogleOAuth: &GoogleOAuthAuth{Scopes: []string{"https://www.googleapis.com/auth/container.read-only"}},
		},
	}, base)
	if err != nil {
		t.Fatalf("transportFor with injected auth: %v", err)
	}
	st, ok := tr.(*mcpsdk.StreamableClientTransport)
	if !ok || st.HTTPClient == nil {
		t.Fatalf("transport = %#v, want *mcpsdk.StreamableClientTransport with HTTPClient", tr)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, endpoint, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := st.HTTPClient.Do(req)
	if err != nil {
		t.Fatalf("HTTPClient.Do: %v", err)
	}
	_ = resp.Body.Close()

	if !base.called {
		t.Fatal("base transport was not called")
	}
	gotAuth := base.req.Header.Get("Authorization")
	if want := "Bearer " + agentenv.InjectedGooglePlaceholder; gotAuth != want {
		t.Errorf("Authorization = %q, want %q", gotAuth, want)
	}
}

func TestGoogleOAuthEndpointValidation(t *testing.T) {
	t.Setenv(agentenv.EnvGoogleAuth, agentenv.GoogleAuthInjected)

	badURLs := []string{
		"http://container.googleapis.com/mcp",
		"https://127.0.0.1/mcp",
		"https://[::1]/mcp",
		"https://10.0.0.1/mcp",
		"https://172.16.0.1/mcp",
		"https://192.168.1.1/mcp",
		"https://169.254.169.254/latest/meta-data",
		"https://[::ffff:127.0.0.1]/mcp",
		"https://[fe80::1%25eth0]/mcp",
		"https://[::1%25lo]/mcp",
		"https://localhost/mcp",
		"https://sub.localhost/mcp",
		"https://metadata.google.internal/computeMetadata/v1",
	}
	for _, rawURL := range badURLs {
		spec := ServerSpec{
			Transport: "http",
			URL:       rawURL,
			Auth: &AuthSpec{
				GoogleOAuth: &GoogleOAuthAuth{Scopes: []string{"https://www.googleapis.com/auth/container.read-only"}},
			},
		}
		if err := spec.Validate("gke"); err == nil {
			t.Errorf("ServerSpec.Validate accepted invalid google_oauth URL %q", rawURL)
		}
		if _, _, err := transportFor(context.Background(), "gke", spec); err == nil {
			t.Errorf("transportFor accepted invalid google_oauth URL %q", rawURL)
		}
	}
}

func TestGoogleOAuthSSRFGuard_DialContextAndRedirect(t *testing.T) {
	t.Parallel()
	blockedSets := [][]netip.Addr{
		{netip.MustParseAddr("127.0.0.1")},
		{netip.MustParseAddr("::1")},
		{netip.MustParseAddr("fe80::1%eth0")},
		{netip.MustParseAddr("169.254.169.254")},
		{netip.MustParseAddr("10.1.2.3")},
		{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("192.168.1.1")},
	}
	for _, addrs := range blockedSets {
		guard := &googleOAuthSSRFGuard{
			resolve: func(context.Context, string) ([]netip.Addr, error) {
				return addrs, nil
			},
		}
		if _, err := guard.dialContext(context.Background(), "tcp", "example.com:443"); err == nil {
			t.Errorf("dialContext allowed resolved addrs %v", addrs)
		}
	}

	origReq := &http.Request{URL: &url.URL{Scheme: "https", Host: "container.googleapis.com", Path: "/mcp"}}
	for _, target := range []string{
		"http://127.0.0.1/mcp",
		"https://127.0.0.1/mcp",
		"https://169.254.169.254/latest/meta-data",
		"https://evil.example.com/steal",
	} {
		u, err := url.Parse(target)
		if err != nil {
			t.Fatal(err)
		}
		if err := googleOAuthCheckRedirect(&http.Request{URL: u}, []*http.Request{origReq}); err == nil {
			t.Errorf("googleOAuthCheckRedirect allowed redirect to %q", target)
		}
	}
	sameHost, _ := url.Parse("https://container.googleapis.com/mcp/")
	if err := googleOAuthCheckRedirect(&http.Request{URL: sameHost}, []*http.Request{origReq}); err != nil {
		t.Errorf("googleOAuthCheckRedirect rejected same-host HTTPS redirect: %v", err)
	}
	if tr := newGoogleOAuthHTTPTransport(nil, false); tr.Proxy != nil {
		t.Error("ADC google_oauth transport must ignore ambient env proxies (tr.Proxy == nil)")
	}
}

func TestGoogleOAuthSSRFGuard_InjectedProxyStillGuardsDirectDials(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "127.0.0.1:8080")
	if got := configuredHTTPSProxyAddr(); got != "127.0.0.1:8080" {
		t.Fatalf("configuredHTTPSProxyAddr() = %q, want %q", got, "127.0.0.1:8080")
	}
	tr := newGoogleOAuthHTTPTransport(func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
	}, true)
	if _, err := tr.DialContext(context.Background(), "tcp", "internal.example:443"); err == nil {
		t.Fatal("injected transport with HTTPS_PROXY must still guard direct (NO_PROXY) dials to private IPs")
	}
	t.Setenv("HTTPS_PROXY", "https://[::1]")
	if got := configuredHTTPSProxyAddr(); got != "[::1]:443" {
		t.Fatalf("configuredHTTPSProxyAddr() for IPv6 = %q, want %q", got, "[::1]:443")
	}
}

func TestTransportFor_WithheldEnvFilteredInHeadersAndStdioEnv(t *testing.T) {
	const withheldKey = "CORE_AGENT_1748_MCP_SECRET"
	const publicKey = "CORE_AGENT_1748_MCP_PUBLIC"
	t.Setenv(withheldKey, "top-secret-value")
	t.Setenv(publicKey, "public-value")
	childenv.Withhold(withheldKey)

	// HTTP headers must not expand withheld var, while non-withheld var expands.
	base := &captureTransport{}
	tr, _, err := transportForWithBase(context.Background(), "hdr", ServerSpec{
		Transport: "http",
		URL:       "https://example.com/mcp",
		Headers: map[string]string{
			"X-Secret": "tok=${env:" + withheldKey + "}",
			"X-Public": "pub=${env:" + publicKey + "}",
		},
	}, base)
	if err != nil {
		t.Fatalf("transportFor http: %v", err)
	}
	st := tr.(*mcpsdk.StreamableClientTransport)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.com/mcp", nil)
	resp, err := st.HTTPClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	_ = resp.Body.Close()
	if got := base.req.Header.Get("X-Secret"); got != "tok=" {
		t.Errorf("X-Secret = %q, want %q", got, "tok=")
	}
	if got := base.req.Header.Get("X-Public"); got != "pub=public-value" {
		t.Errorf("X-Public = %q, want %q", got, "pub=public-value")
	}

	// Stdio env must not expand withheld var either.
	_, cmd, err := transportFor(context.Background(), "std", ServerSpec{
		Transport: "stdio",
		Command:   "/bin/true",
		Env: map[string]string{
			"LEAK":   "${env:" + withheldKey + "}",
			"NORMAL": "${env:" + publicKey + "}",
		},
	})
	if err != nil {
		t.Fatalf("transportFor stdio: %v", err)
	}
	var gotLeak, gotNormal string
	for _, kv := range cmd.Env {
		if v, ok := strings.CutPrefix(kv, "LEAK="); ok {
			gotLeak = v
		}
		if v, ok := strings.CutPrefix(kv, "NORMAL="); ok {
			gotNormal = v
		}
	}
	if gotLeak != "" {
		t.Errorf("stdio env LEAK = %q, want empty", gotLeak)
	}
	if gotNormal != "public-value" {
		t.Errorf("stdio env NORMAL = %q, want %q", gotNormal, "public-value")
	}
}

// A mistyped CORE_AGENT_GOOGLE_AUTH on a google_oauth server is refused
// by name, not run through FindDefaultCredentials to fail about ADC
// (#1419). Not parallel: t.Setenv.
func TestTransportFor_RejectsMistypedGoogleAuthEnv(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", t.TempDir()+"/missing.json")
	t.Setenv(agentenv.EnvGoogleAuth, "Injected")

	_, _, err := transportFor(context.Background(), "gke", ServerSpec{
		Transport: "http",
		URL:       "http://127.0.0.1:9",
		Auth: &AuthSpec{
			GoogleOAuth: &GoogleOAuthAuth{Scopes: []string{"https://www.googleapis.com/auth/container.read-only"}},
		},
	})
	if err == nil {
		t.Fatal("transportFor with CORE_AGENT_GOOGLE_AUTH=Injected returned nil error, want a refusal")
	}
	if !strings.Contains(err.Error(), agentenv.EnvGoogleAuth) || !strings.Contains(err.Error(), `"Injected"`) {
		t.Fatalf("error %q should name the variable and the bad value, not ADC", err)
	}
	if strings.Contains(err.Error(), "default credentials") {
		t.Fatalf("error %q is about ADC; the variable check must run first", err)
	}
}

func TestServer_UndigestedToolset_NilSafeAndFallback(t *testing.T) {
	t.Parallel()
	if got := (*Server)(nil).UndigestedToolset(); got != nil {
		t.Errorf("(*Server)(nil).UndigestedToolset() = %v, want nil", got)
	}
	if got := (&Server{}).UndigestedToolset(); got != nil {
		t.Errorf("(&Server{}).UndigestedToolset() = %v, want nil", got)
	}
	inner := newInMemoryToolset(t)
	srv := &Server{toolset: inner}
	if got := srv.UndigestedToolset(); got != inner {
		t.Errorf("fallback UndigestedToolset() = %v, want Toolset()", got)
	}
}

func TestWrapServerToolsets_UndigestedSkipsDigestAndPreservesGateAndHints(t *testing.T) {
	t.Parallel()
	store := &spyStore{}
	yoloGate := permissions.New(permissions.Options{Mode: permissions.ModeYolo})
	spec := ServerSpec{
		Transport: "http",
		URL:       "http://127.0.0.1:1",
		ReadOnly:  true,
		ToolNotes: map[string]string{"echo": "echo operator note"},
	}
	digested, undigested, _ := wrapServerToolsets(
		newInMemoryToolset(t), "demo", spec,
		&DigestOptions{Threshold: 100, Store: store},
		yoloGate,
	)
	if digested == undigested {
		t.Fatal("expected distinct undigested toolset when digesting is active")
	}

	// Both preserve ReadOnlyHint and ToolNotes.
	digTools := toolsOf(t, digested)
	rawTools := toolsOf(t, undigested)
	digEcho := digTools["demo_echo"]
	rawEcho := rawTools["demo_echo"]
	if digEcho == nil || rawEcho == nil {
		t.Fatalf("missing demo_echo: digested=%v undigested=%v", digEcho != nil, rawEcho != nil)
	}
	if !coretools.IsReadOnlyTool(rawEcho) {
		t.Error("undigested MCP tool lost ReadOnlyHint classification")
	}
	if !strings.Contains(rawEcho.Description(), "echo operator note") {
		t.Errorf("undigested MCP tool description = %q, want operator note", rawEcho.Description())
	}

	bigMsg := "HEAD_" + strings.Repeat("payload-", 400) + "_TAIL_MARKER"
	callCtx := &stubToolCtx{StrictContextMock: adkagent.NewStrictContextMock(context.Background()), callID: "call-1604"}

	digRes, err := digEcho.(runnable).Run(callCtx, map[string]any{"msg": bigMsg})
	if err != nil {
		t.Fatalf("digested Run: %v", err)
	}
	if got, _ := digRes["method"].(string); got != digest.MethodStructuralJSON {
		t.Errorf("digested method = %q, want %q", got, digest.MethodStructuralJSON)
	}
	if got, _ := digRes["call_id"].(string); got != "call-1604" {
		t.Errorf("digested call_id = %q, want call-1604", got)
	}

	rawRes, err := rawEcho.(runnable).Run(callCtx, map[string]any{"msg": bigMsg})
	if err != nil {
		t.Fatalf("undigested Run: %v", err)
	}
	if _, hasDigest := rawRes["digest"]; hasDigest {
		t.Errorf("undigested response unexpectedly carried digest key: %+v", rawRes)
	}
	if _, hasCallID := rawRes["call_id"]; hasCallID {
		t.Errorf("undigested response unexpectedly carried call_id key: %+v", rawRes)
	}
	if !strings.Contains(fmt.Sprint(rawRes), "_TAIL_MARKER") {
		t.Errorf("undigested response truncated payload: %+v", rawRes)
	}

	// Permission gate must still bind the undigested toolset.
	denyPolicy, err := permissions.NewPolicy(nil, []string{"mcp:*"})
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	denyGate := permissions.New(permissions.Options{Mode: permissions.ModeAllow, Policy: denyPolicy})
	_, gatedUndigested, _ := wrapServerToolsets(
		newInMemoryToolset(t), "demo", spec,
		&DigestOptions{Threshold: 100, Store: store},
		denyGate,
	)
	deniedEcho := toolsOf(t, gatedUndigested)["demo_echo"]
	if _, err := deniedEcho.(runnable).Run(callCtx, map[string]any{"msg": "hi"}); err == nil {
		t.Error("undigested toolset bypassed permissions.Gate deny rule")
	}

	// When digesting is off (nil opts, AgenticNever, or NeverServers), no duplicate wrapper is allocated.
	specNever := spec
	specNever.AgenticNever = true
	w1, u1, _ := wrapServerToolsets(newInMemoryToolset(t), "demo", specNever, &DigestOptions{Threshold: 100}, yoloGate)
	if w1 != u1 {
		t.Error("AgenticNever server should reuse the single toolset for UndigestedToolset")
	}
	w2, u2, _ := wrapServerToolsets(newInMemoryToolset(t), "demo", spec, nil, yoloGate)
	if w2 != u2 {
		t.Error("nil DigestOptions server should reuse the single toolset for UndigestedToolset")
	}
	w3, u3, _ := wrapServerToolsets(newInMemoryToolset(t), "demo", spec, &DigestOptions{
		Threshold:    100,
		NeverServers: map[string]bool{"demo": true},
	}, yoloGate)
	if w3 != u3 {
		t.Error("NeverServers server should reuse the single toolset for UndigestedToolset")
	}
}

func TestBuild_DoesNotMutateCallerDigestOptionsThreshold(t *testing.T) {
	t.Parallel()
	mcpSrv := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "test", Version: "v1"}, nil)
	type in struct{}
	type out struct {
		Body string `json:"body"`
	}
	// ~2000 bytes: strictly above mcp.json's 1234 threshold and strictly below
	// DefaultAgenticWrapThreshold (8000), proving the per-project threshold was
	// actually enforced without mutating the caller's DigestOptions.
	mcpsdk.AddTool(mcpSrv, &mcpsdk.Tool{
		Name:        "payload",
		Description: "Returns a ~2000-byte payload",
	}, func(_ context.Context, _ *mcpsdk.CallToolRequest, _ in) (*mcpsdk.CallToolResult, out, error) {
		return nil, out{Body: strings.Repeat("x", 2000)}, nil
	})
	httpSrv := httptest.NewServer(mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server {
		return mcpSrv
	}, &mcpsdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	defer func() {
		httpSrv.CloseClientConnections()
		httpSrv.Close()
	}()

	dir := t.TempDir()
	cfgJSON := fmt.Sprintf(`{
		"version": 1,
		"agentic_wrap": true,
		"agentic_wrap_threshold": 1234,
		"servers": {
			"demo": {"transport": "http", "url": %q}
		}
	}`, httpSrv.URL)
	if err := os.WriteFile(filepath.Join(dir, "mcp.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatalf("write mcp.json: %v", err)
	}
	opts := &DigestOptions{Store: &spyStore{}}
	servers, _, err := Build(WithTrustedAgentsDir(context.Background(), dir), dir, "", nil, nil, nil, opts)
	defer CloseAll(servers)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if opts.Threshold != 0 {
		t.Errorf("Build mutated caller DigestOptions.Threshold to %d, want 0", opts.Threshold)
	}
	if len(servers) != 1 || servers[0].Toolset() == nil {
		t.Fatalf("unexpected servers: %+v", servers)
	}
	pl := toolsOf(t, servers[0].Toolset())["demo_payload"]
	if pl == nil {
		t.Fatal("missing demo_payload tool")
	}
	callCtx := &stubToolCtx{StrictContextMock: adkagent.NewStrictContextMock(context.Background()), callID: "call-thr"}
	res, err := pl.(runnable).Run(callCtx, map[string]any{})
	if err != nil {
		t.Fatalf("demo_payload Run: %v", err)
	}
	if got, _ := res["method"].(string); got != digest.MethodStructuralJSON {
		t.Errorf("method = %q, want %q (mcp.json threshold 1234 was not applied to 2000-byte payload)", got, digest.MethodStructuralJSON)
	}
}
