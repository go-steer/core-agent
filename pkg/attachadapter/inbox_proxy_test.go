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

package attachadapter

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-steer/core-agent/v3/internal/testutil"
	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/attach"
	"github.com/go-steer/core-agent/v3/pkg/auth"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
)

// #860 end to end through the real HTTP attach server (callerMiddleware ->
// turnContext -> POST /inject & POST /wake -> Adapter -> Agent.Run):
// a proxy asserting an operator's identity via X-Asserted-Caller must
// preserve the transport identity in the "[Inbox]" bullet label while a
// direct operator inject under the same effective identity stays bare.
func TestInject_ProxyLabelSurvivesAttachHTTPPath(t *testing.T) {
	t.Parallel()

	a := newEchoAgent(t, agent.WithSession("u-860", "s-860"))
	reg := attach.NewSessionRegistry()
	if _, err := reg.Register(New(a)); err != nil {
		t.Fatal(err)
	}
	srv, err := attach.NewServer(attach.Options{
		Registry:  reg,
		Addr:      "127.0.0.1:0",
		DaemonCtx: t.Context(),
		Authenticator: auth.NewBearerTokenAuth([]auth.User{
			{Identity: "platform-oncall@example.com", Token: "tok_oncall"},
			{Identity: "sa:lookout-watch", Token: "tok_lookout"},
		}, []string{"platform-oncall@example.com"}, []string{"sa:lookout-watch"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.ListenAndServe() }()
	t.Cleanup(func() { _ = srv.Close() })

	var base string
	for deadline := time.Now().Add(2 * time.Second); base == "" && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if addr := srv.Addr(); addr != "" {
			base = "http://" + addr
		}
	}
	if base == "" {
		t.Fatal("attach listener never bound")
	}

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	post := func(path, token, asserted, body string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		if asserted != "" {
			req.Header.Set(auth.HeaderAssertedCaller, asserted)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s (%s): status %d", path, body, resp.StatusCode)
		}
	}

	post("/sessions/s-860/inject", "tok_lookout", "platform-oncall@example.com", `{"message":"watcher alert"}`)
	post("/sessions/s-860/inject", "tok_lookout", "platform-oncall@example.com", `{"message":"deferred watcher alert","wake":false}`)
	post("/sessions/s-860/wake", "tok_lookout", "platform-oncall@example.com", `{"prompt":"watcher wake prompt"}`)
	post("/sessions/s-860/inject", "tok_oncall", "", `{"message":"can you write hello world in Go?"}`)
	post("/sessions/s-860/inject", "tok_lookout", "sa:lookout-watch", `{"message":"self-asserted ping"}`)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var saw string
	for ev, err := range a.Run(ctx, "") {
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if ev == nil || ev.Content == nil || ev.Partial {
			continue
		}
		for _, p := range ev.Content.Parts {
			if p != nil {
				saw += p.Text
			}
		}
	}

	for _, want := range []string{
		"- from platform-oncall@example.com (via sa:lookout-watch): watcher alert",
		"- from platform-oncall@example.com (via sa:lookout-watch): deferred watcher alert",
		"- from platform-oncall@example.com (via sa:lookout-watch): watcher wake prompt",
		"- from platform-oncall@example.com: can you write hello world in Go?",
		"- from sa:lookout-watch: self-asserted ping",
	} {
		if !strings.Contains(saw, want) {
			t.Errorf("model prompt missing %q;\ngot:\n%s", want, saw)
		}
	}
	if strings.Contains(saw, "(via sa:lookout-watch): self-asserted ping") {
		t.Errorf("self-asserted request rendered redundant via clause;\ngot:\n%s", saw)
	}
}

// #860 end to end over POST /sessions/{sid}/resume: a proxied resume
// (steer or continue) through ContextPauseController -> Adapter.AttachResumeContext
// -> Agent.ResumeWithContext must carry "(via <proxy>)" in the "[Inbox]"
// bullet just like POST /inject, while a direct operator resume stays bare
// and never leaks host-framed resume text into ApproverTask (#1175 decision 6).
func TestResume_ProxyLabelSurvivesAttachHTTPPath(t *testing.T) {
	t.Parallel()

	g := permissions.New(permissions.Options{
		Mode:             permissions.ModeAuto,
		Approver:         &testutil.ApproverProbe{},
		ApprovalTimeout:  time.Minute,
		ApproverTaskFrom: []string{"platform-oncall@example.com"},
	})
	a := newEchoAgent(t, agent.WithSession("u-860-resume", "s-860-resume"), agent.WithGate(g))
	reg := attach.NewSessionRegistry()
	if _, err := reg.Register(New(a)); err != nil {
		t.Fatal(err)
	}
	srv, err := attach.NewServer(attach.Options{
		Registry:  reg,
		Addr:      "127.0.0.1:0",
		DaemonCtx: t.Context(),
		Authenticator: auth.NewBearerTokenAuth([]auth.User{
			{Identity: "platform-oncall@example.com", Token: "tok_oncall"},
			{Identity: "sa:lookout-watch", Token: "tok_lookout"},
		}, []string{"platform-oncall@example.com"}, []string{"sa:lookout-watch"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.ListenAndServe() }()
	t.Cleanup(func() { _ = srv.Close() })

	var base string
	for deadline := time.Now().Add(2 * time.Second); base == "" && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if addr := srv.Addr(); addr != "" {
			base = "http://" + addr
		}
	}
	if base == "" {
		t.Fatal("attach listener never bound")
	}

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	postResume := func(token, asserted, body string) {
		t.Helper()
		a.Pause("hold")
		req, err := http.NewRequest(http.MethodPost, base+"/sessions/s-860-resume/resume", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		if asserted != "" {
			req.Header.Set(auth.HeaderAssertedCaller, asserted)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /resume (%s): status %d", body, resp.StatusCode)
		}
	}

	postResume("tok_lookout", "platform-oncall@example.com", `{"steer":"focus on node-3"}`)
	postResume("tok_lookout", "platform-oncall@example.com", `{}`)
	postResume("tok_oncall", "", `{"steer":"check pod logs"}`)
	postResume("tok_lookout", "sa:lookout-watch", `{"steer":"self-asserted steer"}`)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var saw string
	for ev, err := range a.Run(ctx, "") {
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if ev == nil || ev.Content == nil || ev.Partial {
			continue
		}
		for _, p := range ev.Content.Parts {
			if p != nil {
				saw += p.Text
			}
		}
	}

	for _, want := range []string{
		"- from platform-oncall@example.com (via sa:lookout-watch): " + agent.FormatInterruptSteer("focus on node-3"),
		"- from platform-oncall@example.com (via sa:lookout-watch): " + agent.FormatInterruptContinue(),
		"- from platform-oncall@example.com: " + agent.FormatInterruptSteer("check pod logs"),
		"- from sa:lookout-watch: " + agent.FormatInterruptSteer("self-asserted steer"),
	} {
		if !strings.Contains(saw, want) {
			t.Errorf("model prompt missing %q;\ngot:\n%s", want, saw)
		}
	}
	if strings.Contains(saw, "(via sa:lookout-watch): "+agent.FormatInterruptSteer("self-asserted steer")) {
		t.Errorf("self-asserted resume rendered redundant via clause;\ngot:\n%s", saw)
	}
	if got := a.ApproverTask(); got != "" {
		t.Errorf("ApproverTask() = %q, want empty (POST /resume must not populate approver task per #1175 decision 6)", got)
	}
}
