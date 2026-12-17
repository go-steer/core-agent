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
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strings"
)

// uiHandler serves a static SPA asset tree from /ui/*. Unknown
// extension-less paths fall back to index.html so client-side routes
// resolve; named assets (anything with a file extension) 404 cleanly
// when missing. Only GET and HEAD are allowed; any other method gets
// 405 Method Not Allowed.
//
// Wired by Server via uiBypass when Options.UI is non-nil.
func uiHandler(assets fs.FS) http.Handler {
	fileServer := http.FileServer(http.FS(assets))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		clean := path.Clean(r.URL.Path)
		if clean == "/" || clean == "." || clean == "" {
			fileServer.ServeHTTP(w, r)
			return
		}
		// No extension → treat as client-side route → serve index.html.
		if path.Ext(clean) == "" {
			rel := strings.TrimPrefix(clean, "/")
			f, err := assets.Open(rel)
			if err != nil {
				r2 := r.Clone(r.Context())
				r2.URL.Path = "/"
				r2.URL.RawPath = ""
				fileServer.ServeHTTP(w, r2)
				return
			}
			_ = f.Close()
		}
		fileServer.ServeHTTP(w, r)
	})
}

func hasControlOrBackslash(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < 0x20 || b == 0x7f || b == '\\' {
			return true
		}
	}
	return false
}

// matchUIPath reports whether u targets the read-only /ui surface.
//
// Only literal "/ui" and paths directly under "/ui/" match:
//   - When u.RawPath is non-empty, it must carry the literal "/ui" or
//     "/ui/" prefix and no escaped slashes (%2f / %2F), preventing
//     escaped-prefix matches (e.g. /ui%2fapp.js, /%75%69/) and
//     preserving http.FileServer's relative-redirect invariants.
//   - Dot segments ("." and ".."), backslashes, and control bytes
//     (including NUL / %00, which would otherwise trigger 500 on
//     os.DirFS / os.Root) are rejected so crafted URLs fall through to
//     Auth.Middleware (401).
//
// When ok is true:
//   - redirectRoot is true for exact "/ui" (caller redirects 301 → "/ui/").
//   - otherwise relPath is the "/ui"-stripped, cleaned path starting
//     with "/" (preserving a trailing "/" on non-root paths so nested
//     directory indexes serve without losing the /ui prefix).
func matchUIPath(u *url.URL) (relPath string, redirectRoot bool, ok bool) {
	if u == nil {
		return "", false, false
	}
	if u.RawPath != "" {
		if u.RawPath != "/ui" && !strings.HasPrefix(u.RawPath, "/ui/") {
			return "", false, false
		}
		if strings.Contains(strings.ToLower(u.RawPath), "%2f") {
			return "", false, false
		}
	}
	rawPath := u.Path
	if hasControlOrBackslash(rawPath) {
		return "", false, false
	}
	if rawPath == "/ui" {
		return "", true, true
	}
	if !strings.HasPrefix(rawPath, "/ui/") {
		return "", false, false
	}
	for _, seg := range strings.Split(rawPath, "/") {
		if seg == "." || seg == ".." {
			return "", false, false
		}
	}
	cleaned := path.Clean(rawPath)
	if cleaned == "/ui" {
		return "/", false, true
	}
	if !strings.HasPrefix(cleaned, "/ui/") {
		return "", false, false
	}
	rel := strings.TrimPrefix(cleaned, "/ui")
	if strings.HasSuffix(rawPath, "/") && !strings.HasSuffix(rel, "/") {
		rel += "/"
	}
	return rel, false, true
}

// uiBypass serves static SPA assets mounted at /ui and /ui/* ahead of
// Auth.Middleware so a browser can load index.html and its assets on a
// token-authenticated attach listener without hitting a 401 deadlock.
//
// Kept separate from Server.public (publicBypass) so publicBypass
// retains its exact-path-only invariant. Runs inside loopbackHostGuard
// so DNS-rebinding checks still apply on loopback TCP listeners. Every
// attach API endpoint and any crafted traversal path falls through to
// protected (Auth.Middleware).
func uiBypass(ui http.Handler, protected http.Handler) http.Handler {
	if ui == nil {
		return protected
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relPath, redirectRoot, ok := matchUIPath(r.URL)
		if !ok {
			protected.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if redirectRoot {
			http.Redirect(w, r, "/ui/", http.StatusMovedPermanently)
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = relPath
		r2.URL.RawPath = ""
		ui.ServeHTTP(w, r2)
	})
}
