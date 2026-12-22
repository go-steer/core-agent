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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-steer/core-agent/v3/pkg/auth"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
)

// PR D — HTTP-driven permission prompts. Two endpoints:
//
//	GET  /sessions/<sid>/perms/stream    SSE stream of pending prompts
//	POST /sessions/<sid>/perms/respond   operator's decision
//
// The remote TUI's adapter subscribes to /perms/stream; each frame
// becomes a coretui.PermissionRequest displayed in the host TUI's
// modal. When the operator picks a decision, the adapter POSTs to
// /perms/respond and the daemon's blocked AskApproval call unblocks.
//
// Both routes only register when the agent satisfies
// PromptBrokerProvider. Agents without a broker get 501 for both —
// matching the "capability not registered" convention used by the
// other PR A2 mutators.

func (h *handlers) registerPrompts(mux *http.ServeMux) {
	h.routeSession(mux, "GET", "perms/stream", auth.ActionSessionRead, h.doPermsStream)
	h.routeSession(mux, "POST", "perms/respond", auth.ActionSessionWrite, h.doPermsRespond)
}

func (h *handlers) doPermsStream(w http.ResponseWriter, r *http.Request, entry *Entry) {
	provider, ok := entry.Agent.(PromptBrokerProvider)
	if !ok || provider.AttachPromptBroker() == nil {
		http.Error(w, "perms/stream capability not registered", http.StatusNotImplemented)
		return
	}
	broker := provider.AttachPromptBroker()

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "server does not support streaming (no http.Flusher)", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	frames, cleanup := broker.Subscribe(r.Context())
	defer cleanup()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-h.closing:
			// Server shutdown: end the stream so srv.Shutdown can
			// drain instead of waiting out its full timeout on a
			// client that would otherwise stay attached (#488). The
			// client sees EOF and re-subscribes after reconnect.
			return
		case frame, ok := <-frames:
			if !ok {
				return
			}
			buf, jerr := json.Marshal(frame)
			if jerr != nil {
				continue
			}
			if _, werr := fmt.Fprintf(w, "event: prompt\ndata: %s\n\n", buf); werr != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (h *handlers) doPermsRespond(w http.ResponseWriter, r *http.Request, entry *Entry) {
	provider, ok := entry.Agent.(PromptBrokerProvider)
	if !ok || provider.AttachPromptBroker() == nil {
		http.Error(w, "perms/respond capability not registered", http.StatusNotImplemented)
		return
	}
	broker := provider.AttachPromptBroker()

	var req PromptResponse
	if err := readJSON(r, &req, operatorPostMaxBytes); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.ID == "" {
		http.Error(w, "perms/respond: id is required", http.StatusBadRequest)
		return
	}
	decision, ok := DecisionFromWire(req.Decision)
	if !ok {
		http.Error(w, fmt.Sprintf("perms/respond: unknown decision %q (want deny|allow-once|allow-session|allow-session-verb|allow-session-tool|allow-always)", req.Decision), http.StatusBadRequest)
		return
	}
	reason, rerr := denyReason(req.Reason, decision)
	if rerr != nil {
		http.Error(w, rerr.Error(), http.StatusBadRequest)
		return
	}
	if decision != permissions.DecisionDeny && h.enforceACL {
		c, _ := auth.CallerFromContext(r.Context())
		if !auth.Authorize(c, auth.ActionDaemonAdmin, auth.SessionACL{}) {
			if frame, ok := broker.PendingFrame(req.ID); ok {
				switch {
				case frame.Kind == kindToWire(permissions.PromptKindControlPlaneWrite):
					http.Error(w, "perms/respond: approving control-plane writes on a multi-session daemon requires an admin identity because control-plane files govern the shared daemon (#1749)", http.StatusForbidden)
					return
				case frame.Kind == kindToWire(permissions.PromptKindPathScope):
					http.Error(w, "perms/respond: approving out-of-scope path access on a multi-session daemon requires an admin identity because sessions share the daemon's OS user and filesystem (#1749)", http.StatusForbidden)
					return
				case !h.allowNonAdminBash && (frame.Kind == kindToWire(permissions.PromptKindBash) || frame.ToolName == "bash" || frame.PersistTool == "bash"):
					http.Error(w, "perms/respond: approving bash on a multi-session daemon requires an admin identity (or attach.multi_session.allow_non_admin_bash in config) because sessions share the daemon's OS user (#1355)", http.StatusForbidden)
					return
				}
			}
		}
	}
	decision, downgraded := h.capAlways(r, decision)
	// When max_mode is below acceptEdits, cap non-admin allow-session-tool
	// grants on file_write prompts to allow-once so non-admins cannot simulate
	// acceptEdits through /perms/respond (#1749).
	if decision == permissions.DecisionAllowSessionTool && h.enforceACL && h.nonAdminMaxModeBlocksAutoFileWrites() {
		c, _ := auth.CallerFromContext(r.Context())
		if !auth.Authorize(c, auth.ActionDaemonAdmin, auth.SessionACL{}) {
			if frame, ok := broker.PendingFrame(req.ID); ok && frame.Kind == kindToWire(permissions.PromptKindFileWrite) {
				decision, downgraded = permissions.DecisionAllowOnce, true
			}
		}
	}
	// The gate applies any allow on an approver-escalated prompt as
	// allow-once (#1175 decision 11). Say so, rather than acknowledge a
	// standing grant that was never made.
	if capped, ok := broker.escalationCap(req.ID, decision); ok {
		decision, downgraded = capped, true
	}
	approver := verifiedApprover(r.Context())
	if req.Approver != "" && req.Approver != approver {
		if approver == "" {
			http.Error(w, fmt.Sprintf("perms/respond: cannot attribute this decision to %q — this daemon verified no identity for the request, so the approval would be recorded on the strength of the body alone. Front the daemon with the asserted-caller header (X-Asserted-Caller) or enable per-caller auth, then omit the field", req.Approver), http.StatusBadRequest)
			return
		}
		http.Error(w, fmt.Sprintf("perms/respond: approver %q does not match the verified caller %q; omit the field and the server attributes the decision itself", req.Approver, approver), http.StatusBadRequest)
		return
	}
	if err := broker.RespondWith(req.ID, permissions.Approval{Decision: decision, By: approver, Reason: reason}); err != nil {
		// 410, not 404. The prompt DID exist and this caller is
		// answering the right question — they are just late, and the
		// distinction is the whole point of the status: 404 leaves an
		// out-of-band approver unable to tell whether the action went
		// ahead on somebody else's answer, while Gone says the resource
		// was here, is not any more, and is not coming back. The body
		// says the action was not taken, and which of the two ways it
		// ended (#1088) — expired on the gate's clock, or cut with its
		// turn. 404 is left for the ids this broker really cannot place:
		// one already answered, or one it never issued.
		if errors.Is(err, ErrPromptExpired) || errors.Is(err, ErrPromptCanceled) {
			http.Error(w, err.Error(), http.StatusGone)
			return
		}
		if errors.Is(err, ErrPromptNotFound) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, PromptRespondResponse{
		Acknowledged: true,
		Approver:     approver,
		Decision:     decision.String(), // the wire names; TestDecisionWireRoundTrip pins it
		Downgraded:   downgraded,
	})
}

// capAlways downgrades "allow always" to "allow for this session"
// unless the caller is a daemon admin (#1179). An always grant goes
// into the policy every session shares and into .agents/config.json,
// so it widens sessions the answering caller may not even read. The
// bar is the daemon's, not the session's: owning a session is no
// standing to widen others, and any authenticated caller can own one
// by creating it, so an owner's always would leave the hole open. The
// answer is downgraded rather than refused: the call in front of the
// caller still runs, identical calls on that session stay allowed, and
// the response says what was applied. A daemon without ACLs has no
// caller roles to tell apart and is unchanged.
func (h *handlers) capAlways(r *http.Request, d permissions.Decision) (permissions.Decision, bool) {
	if d != permissions.DecisionAllowAlways || !h.enforceACL {
		return d, false
	}
	c, _ := auth.CallerFromContext(r.Context())
	if auth.Authorize(c, auth.ActionDaemonAdmin, auth.SessionACL{}) {
		return d, false
	}
	return permissions.DecisionAllowSession, true
}

// denyReason normalizes a /perms/respond reason (#1165): whitespace
// runs collapse to one space so the model reads a single line, and the
// result is refused, not truncated, when it is over MaxDenyReasonBytes
// or arrives with anything but a deny. A refusal leaves the prompt
// pending, so the operator can send it again.
func denyReason(raw string, d permissions.Decision) (string, error) {
	reason := strings.Join(strings.Fields(raw), " ")
	if reason == "" {
		return "", nil
	}
	if d != permissions.DecisionDeny {
		return "", errors.New("perms/respond: reason is accepted only with decision \"deny\"; an approval that carries text would read to the model as conditions on the call it authorized. Send the approval without it, and use a steer for instructions")
	}
	if len(reason) > MaxDenyReasonBytes {
		return "", fmt.Errorf("perms/respond: reason is %d bytes, over the %d-byte limit; the prompt is still pending, so shorten it and send the deny again", len(reason), MaxDenyReasonBytes)
	}
	return reason, nil
}

// verifiedApprover returns the identity to attribute a permission
// decision to, or "" when the server has nothing it verified.
//
// The identity is the caller-resolution middleware's verdict, the same
// one /whoami reports — never a header re-read here and never a name
// from the request body. An anonymous request contributes nothing even
// though it carries an identity string: the daemon's configured default
// ("anon") is a placeholder, and writing a placeholder into an audit
// line makes an unattributed approval indistinguishable from an
// attributed one, which is the failure the audit line exists to
// prevent. Empty is the honest answer, and the endpoint still works —
// it just records what it can prove.
func verifiedApprover(ctx context.Context) string {
	source, ok := authSourceFromContext(ctx)
	if !ok || source == whoAmISourceAnonymous {
		return ""
	}
	c, _ := auth.CallerFromContext(ctx)
	return c.Identity
}
