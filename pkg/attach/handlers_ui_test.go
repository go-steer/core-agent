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
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func TestUIHandler_ServesIndex(t *testing.T) {
	t.Parallel()
	assets := fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<html>mast-web</html>")},
	}
	mux := http.NewServeMux()
	mux.Handle("/ui/", http.StripPrefix("/ui", uiHandler(assets)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/ui/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "mast-web") {
		t.Fatalf("want index.html body, got %q", string(body))
	}
}

func TestUIHandler_ServesNamedAsset(t *testing.T) {
	t.Parallel()
	assets := fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<html>mast-web</html>")},
		"app.js":     &fstest.MapFile{Data: []byte("console.log('mast-web');")},
	}
	mux := http.NewServeMux()
	mux.Handle("/ui/", http.StripPrefix("/ui", uiHandler(assets)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "console.log") {
		t.Fatalf("want app.js body, got %q", string(body))
	}
}

func TestUIHandler_FallsBackToIndexForClientRoutes(t *testing.T) {
	t.Parallel()
	assets := fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<html>mast-web</html>")},
	}
	mux := http.NewServeMux()
	mux.Handle("/ui/", http.StripPrefix("/ui", uiHandler(assets)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/ui/sessions/abc-123")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200 (index.html fallback), got %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "mast-web") {
		t.Fatalf("want index.html fallback body, got %q", string(body))
	}
}

func TestUIHandler_404sMissingNamedAsset(t *testing.T) {
	t.Parallel()
	assets := fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<html>mast-web</html>")},
	}
	mux := http.NewServeMux()
	mux.Handle("/ui/", http.StripPrefix("/ui", uiHandler(assets)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/ui/missing.png")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("want 404 for missing named asset, got %d", resp.StatusCode)
	}
}

func TestUIHandler_RejectsMutatingMethods(t *testing.T) {
	t.Parallel()
	assets := fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<html>ok</html>")},
	}
	h := uiHandler(assets)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, "/", nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s: status = %d, want 405", method, rec.Code)
		}
		if got := rec.Header().Get("Allow"); got != "GET, HEAD" {
			t.Errorf("%s: Allow = %q, want %q", method, got, "GET, HEAD")
		}
	}
}

func TestMatchUIPath(t *testing.T) {
	t.Parallel()
	cases := []struct {
		path     string
		rawPath  string
		wantRel  string
		wantRed  bool
		wantOkay bool
	}{
		{"/ui", "", "", true, true},
		{"/ui/", "", "/", false, true},
		{"/ui///", "", "/", false, true},
		{"/ui/app.js", "", "/app.js", false, true},
		{"/ui//app.js", "", "/app.js", false, true},
		{"/ui/sub/", "", "/sub/", false, true},
		{"/ui/sessions/abc-123", "", "/sessions/abc-123", false, true},
		{"/ui/.", "", "", false, false},
		{"/ui/sub/.", "", "", false, false},
		{"/ui/../sessions", "", "", false, false},
		{"/ui/..", "", "", false, false},
		{"/ui/a/../b", "", "", false, false},
		{"/ui\\..\\sessions", "", "", false, false},
		{"/ui/foo\x00.js", "", "", false, false},
		{"/ui/app.js", "/ui%2fapp.js", "", false, false},
		{"/ui/", "/%75%69/", "", false, false},
		{"/ui/app.js/", "/ui/app.js%2f", "", false, false},
		{"//ui/", "", "", false, false},
		{"/ui2", "", "", false, false},
		{"/UI/", "", "", false, false},
		{"/sessions", "", "", false, false},
		{"", "", "", false, false},
	}
	for _, tc := range cases {
		u := &url.URL{Path: tc.path, RawPath: tc.rawPath}
		rel, red, ok := matchUIPath(u)
		if rel != tc.wantRel || red != tc.wantRed || ok != tc.wantOkay {
			t.Errorf("matchUIPath(Path=%q, RawPath=%q) = (%q, %v, %v), want (%q, %v, %v)",
				tc.path, tc.rawPath, rel, red, ok, tc.wantRel, tc.wantRed, tc.wantOkay)
		}
	}
	if _, _, ok := matchUIPath(nil); ok {
		t.Error("matchUIPath(nil) = ok, want false")
	}
}

func startBoundTestServer(t *testing.T, opts Options) string {
	t.Helper()
	srv, err := NewServer(opts)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Bind(); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve() }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-errCh
	})
	return srv.Addr()
}

func sendRawRequest(t *testing.T, addr, rawReq string) *http.Response {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := io.WriteString(conn, rawReq); err != nil {
		t.Fatalf("write raw request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestIntegration_UIBypassWithBearerToken(t *testing.T) {
	t.Parallel()
	assets := fstest.MapFS{
		"index.html":     &fstest.MapFile{Data: []byte("<html>spa-root</html>")},
		"app.js":         &fstest.MapFile{Data: []byte("console.log('ok');")},
		"sub/index.html": &fstest.MapFile{Data: []byte("<html>sub-page</html>")},
	}
	addr := startBoundTestServer(t, Options{
		Registry:  NewSessionRegistry(),
		Addr:      "127.0.0.1:0",
		Auth:      AuthConfig{BearerToken: "secret-token"},
		HealthLog: io.Discard,
		UI:        assets,
	})
	base := "http://" + addr
	noRedirect := &http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	// Redirects stay strictly under /ui/.
	for _, tc := range []struct {
		path string
		loc  string
	}{
		{"/ui", "/ui/"},
		{"/ui/index.html", "./"},
		{"/ui/sub", "sub/"},
	} {
		resp, err := noRedirect.Get(base + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != tc.loc {
			t.Errorf("GET %s: status=%d location=%q, want 301 %q", tc.path, resp.StatusCode, resp.Header.Get("Location"), tc.loc)
		}
	}

	// Unauthenticated GET /ui/, HEAD /ui/, GET /ui/app.js, GET /ui/sub/, and client route all succeed.
	for _, tc := range []struct {
		method string
		path   string
		want   int
		substr string
	}{
		{http.MethodGet, "/ui/", http.StatusOK, "spa-root"},
		{http.MethodHead, "/ui/", http.StatusOK, ""},
		{http.MethodGet, "/ui/app.js", http.StatusOK, "console.log('ok')"},
		{http.MethodGet, "/ui/sub/", http.StatusOK, "sub-page"},
		{http.MethodGet, "/ui/sessions/abc", http.StatusOK, "spa-root"},
		{http.MethodGet, "/ui/missing.png", http.StatusNotFound, ""},
	} {
		req, err := http.NewRequest(tc.method, base+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		r, err := noRedirect.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if r.StatusCode != tc.want {
			t.Errorf("%s %s: status=%d, want %d", tc.method, tc.path, r.StatusCode, tc.want)
		}
		if tc.substr != "" && !strings.Contains(string(body), tc.substr) {
			t.Errorf("%s %s: body=%q missing %q", tc.method, tc.path, string(body), tc.substr)
		}
	}

	// Non-GET/HEAD on /ui and /ui/* return 405 with Allow: GET, HEAD.
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/ui"},
		{http.MethodPost, "/ui/"},
		{http.MethodDelete, "/ui/app.js"},
		{http.MethodOptions, "/ui/"},
	} {
		req, _ := http.NewRequest(tc.method, base+tc.path, nil)
		r, err := noRedirect.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusMethodNotAllowed || r.Header.Get("Allow") != "GET, HEAD" {
			t.Errorf("%s %s: status=%d Allow=%q, want 405 GET, HEAD", tc.method, tc.path, r.StatusCode, r.Header.Get("Allow"))
		}
	}

	// API routes remain strictly authenticated.
	r, err := noRedirect.Get(base + "/sessions")
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /sessions: status=%d, want 401", r.StatusCode)
	}
	authedReq, _ := http.NewRequest(http.MethodGet, base+"/sessions", nil)
	authedReq.Header.Set("Authorization", "Bearer secret-token")
	r, err = noRedirect.Do(authedReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("authenticated GET /sessions: status=%d, want 200", r.StatusCode)
	}
}

func TestIntegration_UIBypassTraversalAndHostGuard(t *testing.T) {
	t.Parallel()
	assets := fstest.MapFS{
		"index.html":     &fstest.MapFile{Data: []byte("<html>spa</html>")},
		"app.js":         &fstest.MapFile{Data: []byte("console.log('ok');")},
		"sub/index.html": &fstest.MapFile{Data: []byte("<html>sub</html>")},
	}
	addr := startBoundTestServer(t, Options{
		Registry:  NewSessionRegistry(),
		Addr:      "127.0.0.1:0",
		Auth:      AuthConfig{BearerToken: "secret-token"},
		HealthLog: io.Discard,
		UI:        assets,
	})

	// Traversal, escaped-prefix, escaped-slash, dot-segment, NUL-byte, and
	// backslash attempts sent raw on the wire must never bypass Auth.Middleware.
	for _, rawPath := range []string{
		"/ui/../sessions",
		"/ui/%2e%2e/sessions",
		"/ui/..%2fsessions",
		"/ui/a/../../sessions",
		"/ui/%5c..%5csessions",
		"/ui%2fapp.js",
		"/ui%2findex.html",
		"/ui/app.js%2f",
		"/%75%69/",
		"/ui/foo%00.js",
		"/ui/.",
		"/ui/sub/.",
		"//ui/",
		"/ui2",
	} {
		raw := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", rawPath, addr)
		resp := sendRawRequest(t, addr, raw)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("raw GET %s: status=%d, want 401", rawPath, resp.StatusCode)
		}
	}

	// loopbackHostGuard wraps uiBypass, so a non-loopback Host header
	// on /ui/ is still rejected with 421 Misdirected Request (DNS-rebinding defense).
	raw := "GET /ui/ HTTP/1.1\r\nHost: evil.example\r\nConnection: close\r\n\r\n"
	resp := sendRawRequest(t, addr, raw)
	if resp.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("Host: evil.example on GET /ui/: status=%d, want 421", resp.StatusCode)
	}
}

func TestIntegration_UIBypassWithOSRootAndMultiSession(t *testing.T) {
	t.Parallel()
	outer := t.TempDir()
	secretPath := filepath.Join(outer, "secret.txt")
	if err := os.WriteFile(secretPath, []byte("top-secret-outside-root"), 0o600); err != nil {
		t.Fatal(err)
	}
	uiDir := filepath.Join(outer, "dist")
	if err := os.Mkdir(uiDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(uiDir, "index.html"), []byte("<html>root-fs</html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretPath, filepath.Join(uiDir, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(uiDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	addr := startBoundTestServer(t, Options{
		Registry:            NewSessionRegistry(),
		Addr:                "127.0.0.1:0",
		Auth:                AuthConfig{BearerToken: "secret-token"},
		MultiSessionEnabled: true,
		AllowAnonymous:      false,
		HealthLog:           io.Discard,
		UI:                  root.FS(),
	})

	// Real root-confined static UI loads unauthenticated even with multi-session auth enforced.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Get("http://" + addr + "/ui/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "root-fs") {
		t.Fatalf("GET /ui/: status=%d body=%q, want 200 root-fs", resp.StatusCode, string(body))
	}

	// NUL byte against a real os.Root filesystem must return 401 (never 500).
	nulResp := sendRawRequest(t, addr, fmt.Sprintf("GET /ui/foo%%00.js HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", addr))
	if nulResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /ui/foo%%00.js: status=%d, want 401", nulResp.StatusCode)
	}

	// Symlink escaping uiDir must not serve outside content.
	escResp, err := client.Get("http://" + addr + "/ui/escape.txt")
	if err != nil {
		t.Fatal(err)
	}
	escBody, _ := io.ReadAll(escResp.Body)
	_ = escResp.Body.Close()
	if escResp.StatusCode == http.StatusOK || strings.Contains(string(escBody), "top-secret-outside-root") {
		t.Fatalf("symlink escape served outside file: status=%d body=%q", escResp.StatusCode, string(escBody))
	}

	// Multi-session API remains gated.
	apiResp, err := client.Get("http://" + addr + "/sessions")
	if err != nil {
		t.Fatal(err)
	}
	_ = apiResp.Body.Close()
	if apiResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /sessions: status=%d, want 401", apiResp.StatusCode)
	}
}

func TestIntegration_UIDisabledReturns401(t *testing.T) {
	t.Parallel()
	addr := startBoundTestServer(t, Options{
		Registry:  NewSessionRegistry(),
		Addr:      "127.0.0.1:0",
		Auth:      AuthConfig{BearerToken: "secret-token"},
		HealthLog: io.Discard,
	})
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Get("http://" + addr + "/ui/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("Options.UI == nil: unauthenticated GET /ui/ status=%d, want 401", resp.StatusCode)
	}
}
