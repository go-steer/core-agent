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
	"errors"
	"fmt"
	"net/http"

	"github.com/go-steer/core-agent/v3/pkg/auth"
)

// createSessionResponse is the JSON body returned by POST /sessions
// on success. AppName + SessionID identify the new session; URL is
// the per-session base URL the client should subsequently address
// (events / inject / status / etc. live underneath it); MaxInjectBytes
// advertises the body cap enforced on POST /inject and POST /resume
// (#1678).
type createSessionResponse struct {
	AppName   string `json:"app"`
	UserID    string `json:"user"`
	SessionID string `json:"sessionID"`
	// URL is normally ABSOLUTE — scheme + host, echoed back from the
	// Host header of the request that created the session, so a client
	// behind a proxy or port-forward gets the address it actually used
	// (see sessionURL). It degrades to a bare "/sessions/app/sid" path
	// only when the request carried no Host at all.
	//
	// So it is neither reliably a path nor reliably absolute, and a
	// client that concatenates its own base onto it produces
	// "http://host/http://host/sessions/..." in the common case.
	// Use it as-is; if you must have a base, parse it and take what
	// you need rather than prefixing.
	URL string `json:"url"`
	// MaxInjectBytes is the resolved request-body cap (in bytes) that
	// this daemon enforces on POST /inject and POST /resume — either
	// Options.MaxInjectBytes or DefaultMaxInjectBytes (#1678). Machine
	// callers read it on session creation so they can fit their first
	// inject without guessing or risking a 400. Always populated (no
	// omitempty); callers talking to an older daemon where the key is
	// absent should assume the pre-#1676 fixed 8 KiB cap.
	MaxInjectBytes int64 `json:"max_inject_bytes"`
}

// createSession is the POST /sessions handler. The endpoint is the
// programmatic counterpart to the TUI's "+ New session" picker row
// (cmd/core-agent-tui) — a multi-session-aware operator (or chat-bot)
// creates a fresh session owned by the authenticated caller and
// receives back the session triple + URL to attach to.
//
// Authorization: every authenticated caller may create their own
// session. The Owner of the resulting ACL is the caller's identity,
// so SessionWrite / SessionAdmin on the new session work without
// further configuration. Anonymous callers (Caller.Identity == "")
// are rejected with 401 — an unowned session is not creatable via
// this path (legacy Register exists for the daemon's own startup).
//
// The request body is OPTIONAL and, when present, may carry `viewers`
// and `contributors` for the new session's ACL (#797). A creator
// generally knows its audience at creation time — an agent opening a
// session about an incident knows which on-call group should be able
// to answer it — and stamping them here means the first reply works
// rather than 404ing until somebody remembers to PATCH the ACL.
// `owner` is rejected rather than honoured: the Owner is always the
// authenticated caller, and a body that appeared to set someone else
// would be a security-relevant lie.
//
// 400 on a malformed body or an `owner` field. 501 when SessionFactory
// is not configured (older deployments that don't support on-demand
// creation). 500 when the factory itself errors. 409 when the factory
// returns a Registrant whose (app, user, sid) triple is already
// registered — a stale SessionID race that almost certainly means the
// factory's generator is buggy.
func (h *handlers) createSession(w http.ResponseWriter, r *http.Request) {
	if h.factory == nil {
		http.Error(w, "POST /sessions not supported: this daemon does not have a SessionFactory configured (in core-agent: pass --attach-token or enable attach.multi_session; auth.token_identity serves the attach token as its one caller)", http.StatusNotImplemented)
		return
	}
	caller, _ := auth.CallerFromContext(r.Context())
	if caller.Identity == "" {
		// Without a real identity we can't stamp an Owner, and an
		// unowned session would be admin-only-accessible (which the
		// caller couldn't even see). Better to surface the misconfig.
		http.Error(w, "POST /sessions requires an authenticated caller (none on request context)", http.StatusUnauthorized)
		return
	}
	// Parsed before the factory runs: a rejected body must not leave a
	// constructed agent and a live wake loop behind.
	var req sessionACLRequest
	if err := decodePOSTOptional(r, &req); err != nil {
		http.Error(w, fmt.Sprintf("create session: %v", err), http.StatusBadRequest)
		return
	}
	// Owner is the authenticated caller, full stop. Refused rather than
	// ignored: a caller that sent someone else's identity has a wrong
	// model of this endpoint, and silently overriding it would let that
	// model survive. There is no live ACL to compare against here (the
	// session doesn't exist yet), so unlike PATCH this check can't be
	// deferred to the registry.
	if req.Owner != nil && *req.Owner != caller.Identity {
		http.Error(w, fmt.Sprintf(
			"create session: owner is not settable (the new session is owned by the authenticated caller %q, request said %q); omit the field",
			caller.Identity, *req.Owner), http.StatusBadRequest)
		return
	}
	acl := req.apply(auth.SessionACL{Owner: caller.Identity})

	ag, cancelOnEvict, err := h.factory(r.Context(), caller)
	if err != nil {
		http.Error(w, fmt.Sprintf("create session: %v", err), http.StatusInternalServerError)
		return
	}
	if ag == nil {
		if cancelOnEvict != nil {
			cancelOnEvict()
		}
		http.Error(w, "create session: factory returned nil Registrant", http.StatusInternalServerError)
		return
	}

	entry, err := h.reg.RegisterOwnedWithACL(ag, acl, cancelOnEvict)
	if err != nil {
		// Registration failed — cancel the factory's wake loop so
		// it doesn't leak. Wake-loop goroutine started before this
		// handler was reached; nobody else holds the cancel.
		if cancelOnEvict != nil {
			cancelOnEvict()
		}
		if errors.Is(err, ErrSessionExists) {
			http.Error(w, fmt.Sprintf("create session: %v", err), http.StatusConflict)
			return
		}
		http.Error(w, fmt.Sprintf("create session: register: %v", err), http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusCreated, createSessionResponse{
		AppName:        entry.AppName,
		UserID:         entry.UserID,
		SessionID:      entry.SessionID,
		URL:            sessionURL(r, entry),
		MaxInjectBytes: h.maxInjectBytes(),
	})
}

// sessionURL returns the per-session base path for the supplied
// entry, derived from the request's Host header so the response URL
// is the one the client used to reach us (proxies, mTLS-fronted
// listeners, port-forwards all just work). Falls back to the
// qualified path when no Host is set.
func sessionURL(r *http.Request, entry *Entry) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	if host == "" {
		return fmt.Sprintf("/sessions/%s/%s", entry.AppName, entry.SessionID)
	}
	return fmt.Sprintf("%s://%s/sessions/%s/%s", scheme, host, entry.AppName, entry.SessionID)
}
