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
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-steer/core-agent/v3/pkg/auth"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
)

// TestAC2_MultiSessionNonAdminPromptKinds verifies that on a multi-session
// daemon, non-admin callers cannot approve PromptKindControlPlaneWrite or
// PromptKindPathScope prompts even when allowNonAdminBash is true, while
// denying them and admin approvals still succeed (#1749).
func TestAC2_MultiSessionNonAdminPromptKinds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		kind permissions.PromptKind
		tool string
	}{
		{"control_plane_write", permissions.PromptKindControlPlaneWrite, "write_file"},
		{"path_scope", permissions.PromptKindPathScope, "read_file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mux, broker := ownedPromptFixtureWithBash(t, true)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			resCh := make(chan permissions.Decision, 1)
			go func() {
				d, _ := broker.AskApproval(ctx, permissions.PromptRequest{
					Kind:     tc.kind,
					ToolName: tc.tool,
					Detail:   "sensitive target",
				})
				resCh <- d
			}()
			frames := waitForPending(t, broker, 1)
			id := frames[0].ID

			// Non-admin owner approving -> 403 Forbidden.
			r, rr := respondRequest(t, `{"id":"`+id+`","decision":"allow-once"}`, auth.Caller{Identity: "owner@example.com"}, whoAmISourceBearer)
			mux.ServeHTTP(rr, r)
			if rr.Code != http.StatusForbidden {
				t.Fatalf("non-admin approve %s: status = %d, want 403 (body=%s)", tc.name, rr.Code, rr.Body.String())
			}

			// Admin approving -> 200 OK.
			rAdmin, rrAdmin := respondRequest(t, `{"id":"`+id+`","decision":"allow-once"}`, auth.Caller{Identity: "root@example.com", Admin: true}, whoAmISourceBearer)
			mux.ServeHTTP(rrAdmin, rAdmin)
			if rrAdmin.Code != http.StatusOK {
				t.Fatalf("admin approve %s: status = %d, want 200 (body=%s)", tc.name, rrAdmin.Code, rrAdmin.Body.String())
			}
			if got := <-resCh; got != permissions.DecisionAllowOnce {
				t.Errorf("resolved decision = %v, want allow-once", got)
			}

			// Non-admin owner CAN still deny.
			resDeny := make(chan permissions.Decision, 1)
			go func() {
				d, _ := broker.AskApproval(ctx, permissions.PromptRequest{
					Kind:     tc.kind,
					ToolName: tc.tool,
					Detail:   "sensitive target deny",
				})
				resDeny <- d
			}()
			framesDeny := waitForPending(t, broker, 1)
			rDeny, rrDeny := respondRequest(t, `{"id":"`+framesDeny[0].ID+`","decision":"deny"}`, auth.Caller{Identity: "owner@example.com"}, whoAmISourceBearer)
			mux.ServeHTTP(rrDeny, rDeny)
			if rrDeny.Code != http.StatusOK {
				t.Fatalf("non-admin deny %s: status = %d, want 200 (body=%s)", tc.name, rrDeny.Code, rrDeny.Body.String())
			}
			if got := <-resDeny; got != permissions.DecisionDeny {
				t.Errorf("resolved deny decision = %v, want deny", got)
			}
		})
	}
}

type permModeAndAllowStub struct {
	permModeStub
}

func (*permModeAndAllowStub) AttachAddAllow([]string) error { return nil }
func (*permModeAndAllowStub) AttachAddDeny([]string) error  { return nil }

// TestAC2_MultiSessionNonAdminMaxMode verifies attach.multi_session.max_mode
// caps non-admin mode switches (including acceptEdits) in POST /perms/mode and
// filters SettableModes in GET /perms (#1749).
func TestAC2_MultiSessionNonAdminMaxMode(t *testing.T) {
	t.Parallel()
	reg := NewSessionRegistry()
	stub := &permModeAndAllowStub{permModeStub: permModeStub{stubRegistrant: stubRegistrant{app: "core-agent", user: "u", sid: "s-mode"}}}
	if _, err := reg.RegisterOwned(stub, "alice"); err != nil {
		t.Fatalf("RegisterOwned: %v", err)
	}
	h := &handlers{
		reg:             reg,
		pool:            newBroadcasterPool(),
		enforceACL:      true,
		nonAdminMaxMode: permissions.ModeAsk,
	}
	mux := http.NewServeMux()
	h.registerOperatorState(mux)

	alice := auth.Caller{Identity: "alice"}
	admin := auth.Caller{Identity: "root", Admin: true}

	// Non-admin blocked from acceptEdits, auto, yolo when max_mode=ask.
	for _, blocked := range []string{"acceptEdits", "auto", "yolo"} {
		req := httptest.NewRequest(http.MethodPost, "/sessions/core-agent/s-mode/perms/mode",
			bytes.NewBufferString(`{"mode":"`+blocked+`"}`))
		req = req.WithContext(auth.WithCaller(req.Context(), alice))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("non-admin mode=%s with max_mode=ask: status = %d, want 403", blocked, rec.Code)
		}
	}

	// Non-admin allowed to switch to plan and ask.
	for _, okMode := range []string{"plan", "ask"} {
		req := httptest.NewRequest(http.MethodPost, "/sessions/core-agent/s-mode/perms/mode",
			bytes.NewBufferString(`{"mode":"`+okMode+`"}`))
		req = req.WithContext(auth.WithCaller(req.Context(), alice))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("non-admin mode=%s with max_mode=ask: status = %d, want 200 (body=%s)", okMode, rec.Code, rec.Body.String())
		}
	}

	// Admin still allowed to switch to acceptEdits.
	reqAdmin := httptest.NewRequest(http.MethodPost, "/sessions/core-agent/s-mode/perms/mode",
		bytes.NewBufferString(`{"mode":"acceptEdits"}`))
	reqAdmin = reqAdmin.WithContext(auth.WithCaller(reqAdmin.Context(), admin))
	recAdmin := httptest.NewRecorder()
	mux.ServeHTTP(recAdmin, reqAdmin)
	if recAdmin.Code != http.StatusOK {
		t.Errorf("admin mode=acceptEdits with max_mode=ask: status = %d, want 200", recAdmin.Code)
	}

	// GET /perms filters SettableModes for non-admin according to max_mode.
	reqGet := httptest.NewRequest(http.MethodGet, "/sessions/core-agent/s-mode/perms", nil)
	reqGet = reqGet.WithContext(auth.WithCaller(reqGet.Context(), alice))
	recGet := httptest.NewRecorder()
	mux.ServeHTTP(recGet, reqGet)
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET /perms: status = %d, want 200", recGet.Code)
	}
	var info PermsInfo
	if err := json.Unmarshal(recGet.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode GET /perms: %v", err)
	}
	for _, m := range info.SettableModes {
		if m == "acceptEdits" || m == "auto" || m == "yolo" {
			t.Errorf("GET /perms exposed mode %q above max_mode=ask for non-admin: %v", m, info.SettableModes)
		}
	}

	// Skeptic F6: non-admin cannot add write_file:** via POST /perms/allow when
	// max_mode < acceptEdits.
	reqAllow := httptest.NewRequest(http.MethodPost, "/sessions/core-agent/s-mode/perms/allow",
		bytes.NewBufferString(`{"patterns":["write_file:**"]}`))
	reqAllow = reqAllow.WithContext(auth.WithCaller(reqAllow.Context(), alice))
	recAllow := httptest.NewRecorder()
	mux.ServeHTTP(recAllow, reqAllow)
	if recAllow.Code != http.StatusForbidden {
		t.Errorf("non-admin POST /perms/allow write_file:** with max_mode=ask: status = %d, want 403", recAllow.Code)
	}

	// Surveyor nit: unknown NonAdminMaxMode fails closed.
	hBad := &handlers{enforceACL: true, nonAdminMaxMode: permissions.Mode("unknown")}
	if allowed, _ := hBad.nonAdminModeAllowed(permissions.ModeAsk); allowed {
		t.Error("unknown NonAdminMaxMode failed open for ModeAsk")
	}
	if !hBad.nonAdminMaxModeBlocksAutoFileWrites() {
		t.Error("unknown NonAdminMaxMode did not block auto file writes")
	}
}
