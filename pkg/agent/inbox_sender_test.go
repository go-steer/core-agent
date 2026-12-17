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

package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/auth"
)

// The bug these cover, observed live in session
// 01a03f1e-e215-7acd-81a9-6e4654d91325: a multi-session daemon has
// exactly one write door, POST /sessions/{sid}/inject, so an operator's
// typed "who are you?" and a watcher's k8s-event payload landed in the
// same queue and rendered byte-identically. The turn that answered them
// got the bundle framing — the machine-signal framing — whose branches
// all presupposed the message related to work already in flight. The
// agent had just triaged an OOMKill, so it answered three unrelated
// operator questions in a row with three variations of the same closed-
// incident recap.
//
// Two independent fixes, one per test group below: label who sent each
// bullet, and give the guidance a branch for "someone asked you
// something new".

// TestPrependInboxMessages_LabelsTheSender: the bullet has to say who
// sent it, or the model has nothing to distinguish a person's question
// from a watcher's signal. Fails on pre-fix code, which had no senders
// parameter at all.
func TestPrependInboxMessages_LabelsTheSender(t *testing.T) {
	t.Parallel()

	msgs := []string{"who are you?", `{"kind":"pod.oomkill","pod":"api-7d9"}`}
	senders := []string{"platform-oncall@example.com", "sa:lookout-watch"}

	for _, tc := range []struct {
		name            string
		bundleIsTheTurn bool
	}{
		{"bundle framing", true},
		{"bare list framing", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := prependInboxMessages("", msgs, senders, nil, tc.bundleIsTheTurn)
			if !strings.Contains(got, "- from platform-oncall@example.com: who are you?") {
				t.Errorf("the operator's question is unattributed:\n%s", got)
			}
			if !strings.Contains(got, `- from sa:lookout-watch: {"kind":"pod.oomkill"`) {
				t.Errorf("the watcher's signal is unattributed:\n%s", got)
			}
		})
	}
}

// TestPrependInboxMessages_UnknownSendersRenderUnchanged: the legacy
// Inject path, the CLI, and any out-of-band caller queue without an
// identity, and single-user deployments are entirely made of those. A
// missing identity must cost nothing — not a label, not an empty
// "from : " prefix, not a byte.
func TestPrependInboxMessages_UnknownSendersRenderUnchanged(t *testing.T) {
	t.Parallel()

	msgs := []string{"deadline moved up to 14:00", "pause file writes"}
	want := "[Inbox]\n" +
		"- deadline moved up to 14:00\n" +
		"- pause file writes" +
		"\n\n---\n\n" +
		"what's next?"

	for _, tc := range []struct {
		name    string
		senders []string
	}{
		{"nil senders", nil},
		{"empty identities", []string{"", ""}},
		{"short slice", []string{""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := prependInboxMessages("what's next?", msgs, tc.senders, nil, false); got != want {
				t.Errorf("unattributed messages changed shape:\n got:  %q\n want: %q", got, want)
			}
		})
	}
}

// TestPrependInboxMessages_PartialSendersLabelOnlyWhatIsKnown: a batch
// can mix an identified inject with an unidentified one, and guessing a
// label for the second would be worse than leaving it off.
func TestPrependInboxMessages_PartialSendersLabelOnlyWhatIsKnown(t *testing.T) {
	t.Parallel()

	got := prependInboxMessages("", []string{"first", "second"}, []string{"", "sa:lookout-watch"}, nil, true)
	if !strings.Contains(got, "- first\n") {
		t.Errorf("the unidentified message picked up a label:\n%s", got)
	}
	if !strings.Contains(got, "- from sa:lookout-watch: second\n") {
		t.Errorf("the identified message lost its label:\n%s", got)
	}
}

// TestInboxGuidance_AnswersNewQuestionsFirst: every pre-fix branch
// presupposed the message related to work already in flight — dedup it,
// fold it in, defer it, or wrap up — so a plain question fell through
// to the two branches that say do not re-open the work. The new branch
// has to come FIRST, because the model reads the list in order and the
// corroboration branch is very persuasive when everything looks like a
// signal.
func TestInboxGuidance_AnswersNewQuestionsFirst(t *testing.T) {
	t.Parallel()

	const newQuestion = "- A new question, request, or topic"
	i := strings.Index(inboxHandlingGuidance, newQuestion)
	if i < 0 {
		t.Fatalf("guidance has no branch for a message that is simply a new ask:\n%s", inboxHandlingGuidance)
	}
	corroboration := strings.Index(inboxHandlingGuidance, "- Corroborating detail")
	if corroboration < 0 {
		t.Fatalf("the #697 corroboration branch is load-bearing and must stay:\n%s", inboxHandlingGuidance)
	}
	if i > corroboration {
		t.Errorf("the new-question branch must precede the corroboration branch, which otherwise catches the question first:\n%s",
			inboxHandlingGuidance)
	}
	if !strings.Contains(inboxHandlingGuidance, "Summarizing work you already reported is not a response to a new question") {
		t.Errorf("the guidance does not name the observed failure mode — re-summarizing the last incident:\n%s",
			inboxHandlingGuidance)
	}
}

// TestRun_OperatorAndWatcherAreDistinguishable is the end-to-end shape
// of the live failure, on the path the daemon takes: two injects with
// different identities, drained into one wake-driven turn. The echo
// mock hands back the prompt the model saw.
func TestRun_OperatorAndWatcherAreDistinguishable(t *testing.T) {
	t.Parallel()
	a := newDeferredTestAgent(t)

	if err := a.InjectAs(`{"kind":"pod.oomkill","pod":"api-7d9"}`, auth.Caller{Identity: "sa:lookout-watch"}); err != nil {
		t.Fatalf("InjectAs: %v", err)
	}
	if err := a.InjectAs("can you help me with something else?", auth.Caller{Identity: "platform-oncall@example.com"}); err != nil {
		t.Fatalf("InjectAs: %v", err)
	}

	var saw string
	for ev, err := range a.Run(context.Background(), "") {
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
	if !strings.Contains(saw, "from platform-oncall@example.com: can you help me with something else?") {
		t.Errorf("the operator's question reached the model with no attribution; got %q", saw)
	}
	if !strings.Contains(saw, "from sa:lookout-watch:") {
		t.Errorf("the watcher's signal reached the model with no attribution; got %q", saw)
	}
	if !strings.Contains(saw, "A new question, request, or topic") {
		t.Errorf("the turn's guidance had no branch for the operator's question; got %q", saw)
	}
}

// TestPrependInboxMessages_AutoContinueIsNotASender: auto-continue
// injects its "[system note] the turn was interrupted" through the same
// inbox, stamped with AutoContinueOriginator so the pause gate and the
// #624 stand-down can recognise it. That identity is bookkeeping, not a
// correspondent — labelling it would leak machinery in front of a note
// that already carries its own bracketed framing.
func TestPrependInboxMessages_AutoContinueIsNotASender(t *testing.T) {
	t.Parallel()

	note := "[system note] The previous turn was interrupted."
	got := prependInboxMessages("", []string{note, "and roll it back"},
		[]string{AutoContinueOriginator, "platform-oncall@example.com"}, nil, true)

	if strings.Contains(got, AutoContinueOriginator) {
		t.Errorf("auto-continue's bookkeeping identity leaked into the model's prompt:\n%s", got)
	}
	if !strings.Contains(got, "- "+note+"\n") {
		t.Errorf("the system note changed shape:\n%s", got)
	}
	// A real sender in the same bundle still gets its label.
	if !strings.Contains(got, "- from platform-oncall@example.com: and roll it back") {
		t.Errorf("suppressing auto-continue's label suppressed everyone's:\n%s", got)
	}
}

// TestFormatAutoContinueInbox_StaysUnlabelled: the one surface where
// provenance was never ambiguous. Its header already says the notes are
// the operator's, so a per-bullet identity would be redundant — and
// auto-continue's own note is injected under AutoContinueOriginator,
// which is machinery the model has no reason to see.
func TestFormatAutoContinueInbox_StaysUnlabelled(t *testing.T) {
	t.Parallel()

	got := FormatAutoContinueInbox([]string{"stop", "actually, carry on"})
	// Bullets only — the shared guidance below them says "a message
	// from a person", which is prose, not a label.
	if strings.Contains(got, "- from ") {
		t.Errorf("auto-continue notes picked up sender labels:\n%s", got)
	}
	if !strings.Contains(got, "- stop\n") || !strings.Contains(got, "- actually, carry on\n") {
		t.Errorf("auto-continue bullets changed shape:\n%s", got)
	}
}

// TestPrependInboxMessages_LabelsProxy: #860 — when an inject arrived
// through a proxy asserting another caller's identity, the bullet must
// include "(via <proxy>)" so a watcher asserting an operator's identity
// does not render identically to the operator typing directly. When the
// proxy is empty or equals the sender identity, the label stays
// unchanged.
func TestPrependInboxMessages_LabelsProxy(t *testing.T) {
	t.Parallel()

	msgs := []string{
		`{"kind":"family.member","family":"CrashLoopBackOff"}`,
		"can you write hello world in Go?",
		"self-asserted heartbeat",
	}
	senders := []string{
		"platform-oncall@example.com",
		"platform-oncall@example.com",
		"sa:lookout-watch",
	}
	proxies := []string{
		"sa:lookout-watch",
		"",
		"sa:lookout-watch",
	}

	for _, tc := range []struct {
		name            string
		bundleIsTheTurn bool
	}{
		{"bundle framing", true},
		{"bare list framing", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := prependInboxMessages("", msgs, senders, proxies, tc.bundleIsTheTurn)
			if !strings.Contains(got, `- from platform-oncall@example.com (via sa:lookout-watch): {"kind":"family.member"`) {
				t.Errorf("proxied watcher payload lost its transport identity:\n%s", got)
			}
			if !strings.Contains(got, "- from platform-oncall@example.com: can you write hello world in Go?") {
				t.Errorf("direct operator question changed shape or picked up a via clause:\n%s", got)
			}
			if !strings.Contains(got, "- from sa:lookout-watch: self-asserted heartbeat") {
				t.Errorf("proxy==sender should render without a redundant via clause:\n%s", got)
			}
			if strings.Contains(got, "(via sa:lookout-watch): self-asserted heartbeat") {
				t.Errorf("proxy==sender must not render a redundant via clause:\n%s", got)
			}
		})
	}
}

// TestPrependInboxMessages_ProxyEdgeCases pins boundary inputs for
// proxies: a shorter proxies slice is legal, an empty sender with a
// non-empty proxy stays unlabelled (never malformed "from  (via ...):"),
// and AutoContinueOriginator stays unlabelled even if a proxy is passed.
func TestPrependInboxMessages_ProxyEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("short proxies slice", func(t *testing.T) {
		t.Parallel()
		got := prependInboxMessages("",
			[]string{"first", "second"},
			[]string{"alice@example.com", "bob@example.com"},
			[]string{"sa:relay"},
			true,
		)
		if !strings.Contains(got, "- from alice@example.com (via sa:relay): first\n") {
			t.Errorf("first bullet missing proxy label:\n%s", got)
		}
		if !strings.Contains(got, "- from bob@example.com: second\n") {
			t.Errorf("second bullet beyond len(proxies) changed shape:\n%s", got)
		}
	})

	t.Run("empty sender with proxy stays unlabelled", func(t *testing.T) {
		t.Parallel()
		got := prependInboxMessages("", []string{"orphan"}, []string{""}, []string{"sa:relay"}, false)
		want := "[Inbox]\n- orphan"
		if got != want {
			t.Errorf("empty sender with proxy:\n got:  %q\n want: %q", got, want)
		}
	})

	t.Run("auto-continue with proxy stays unlabelled", func(t *testing.T) {
		t.Parallel()
		note := "[system note] The previous turn was interrupted."
		got := prependInboxMessages("", []string{note}, []string{AutoContinueOriginator}, []string{"sa:relay"}, false)
		want := "[Inbox]\n- " + note
		if got != want {
			t.Errorf("auto-continue with proxy:\n got:  %q\n want: %q", got, want)
		}
	})

	t.Run("negative index is safe", func(t *testing.T) {
		t.Parallel()
		if got := senderPrefix([]string{"alice@example.com"}, []string{"sa:relay"}, -1); got != "" {
			t.Errorf("senderPrefix with negative index = %q, want empty", got)
		}
	})
}

// TestRun_ProxiedWatcherAndDirectOperatorAreDistinguishable reproduces
// #860 end to end across Agent.InjectAsContextWithID,
// Agent.QueueAsContextWithID, and Agent.Run on both the wake-driven
// bundle path and the operator-prompted bare-list path.
func TestRun_ProxiedWatcherAndDirectOperatorAreDistinguishable(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		prompt string
	}{
		{"wake-driven bundle turn", ""},
		{"operator-prompted bare list turn", "what should we check first?"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newDeferredTestAgent(t)

			proxiedCtx := auth.WithProxyBy(context.Background(), "sa:lookout-watch")
			if _, err := a.InjectAsContextWithID(
				proxiedCtx,
				`{"kind":"family.member","family":"CrashLoopBackOff"}`,
				auth.Caller{Identity: "platform-oncall@example.com"},
			); err != nil {
				t.Fatalf("InjectAsContextWithID (proxied): %v", err)
			}
			if _, err := a.QueueAsContextWithID(
				proxiedCtx,
				`{"kind":"family.member","family":"OOMKilled"}`,
				auth.Caller{Identity: "platform-oncall@example.com"},
			); err != nil {
				t.Fatalf("QueueAsContextWithID (proxied): %v", err)
			}
			if _, err := a.InjectAsContextWithID(
				context.Background(),
				"can you write hello world in Go?",
				auth.Caller{Identity: "platform-oncall@example.com"},
			); err != nil {
				t.Fatalf("InjectAsContextWithID (direct): %v", err)
			}
			selfProxyCtx := auth.WithProxyBy(context.Background(), "sa:self")
			if err := a.InjectAsContext(
				selfProxyCtx,
				"self-asserted ping",
				auth.Caller{Identity: "sa:self"},
			); err != nil {
				t.Fatalf("InjectAsContext (self-proxy): %v", err)
			}

			var saw string
			for ev, err := range a.Run(context.Background(), tc.prompt) {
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

			if !strings.Contains(saw, `- from platform-oncall@example.com (via sa:lookout-watch): {"kind":"family.member","family":"CrashLoopBackOff"}`) {
				t.Errorf("waking proxied watcher payload missing (via ...) label; got %q", saw)
			}
			if !strings.Contains(saw, `- from platform-oncall@example.com (via sa:lookout-watch): {"kind":"family.member","family":"OOMKilled"}`) {
				t.Errorf("deferred proxied watcher payload missing (via ...) label; got %q", saw)
			}
			if !strings.Contains(saw, "- from platform-oncall@example.com: can you write hello world in Go?") {
				t.Errorf("direct operator question did not render without via clause; got %q", saw)
			}
			if !strings.Contains(saw, "- from sa:self: self-asserted ping") {
				t.Errorf("self-proxied message should render without redundant via clause; got %q", saw)
			}
			if strings.Contains(saw, "(via sa:self)") {
				t.Errorf("self-proxied message rendered redundant via clause; got %q", saw)
			}
		})
	}
}

// TestRun_ProxiedResumeWithContextCarriesProxyLabel: #860 — ResumeWithContext
// carries auth.ProxyByFromContext onto queued steer/continue messages so a
// proxied resume cannot masquerade as a direct operator resume, while still
// skipping wire.DirectCaller so host-framed resume text never becomes the
// auto-mode approver's task (#1175 decision 6).
func TestRun_ProxiedResumeWithContextCarriesProxyLabel(t *testing.T) {
	t.Parallel()

	a := newDeferredTestAgent(t)
	a.Pause("hold")

	proxiedCtx := auth.WithProxyBy(context.Background(), "sa:lookout-watch")
	resumed, err := a.ResumeWithContext(
		proxiedCtx,
		wire.ResumeModeSteer,
		FormatInterruptSteer("focus on node-3"),
		auth.Caller{Identity: "platform-oncall@example.com"},
	)
	if err != nil {
		t.Fatalf("ResumeWithContext (proxied): %v", err)
	}
	if !resumed {
		t.Fatalf("ResumeWithContext reported resumed=false against paused agent")
	}

	// Direct resume carrying wire.DirectCaller must stay bare and must not
	// stamp taskCaller (#1175 decision 6).
	directCtx := wire.WithDirectCaller(context.Background(), "platform-oncall@example.com")
	if _, err := a.ResumeWithContext(
		directCtx,
		wire.ResumeModeSteer,
		FormatInterruptSteer("check pod logs"),
		auth.Caller{Identity: "platform-oncall@example.com"},
	); err != nil {
		t.Fatalf("ResumeWithContext (direct): %v", err)
	}

	// Inspect the drained batch directly on a fresh agent to verify skipTask
	// leaves taskCaller/taskText empty even with DirectCaller on ctx.
	b := newDeferredTestAgent(t)
	if _, err := b.ResumeWithContext(
		directCtx,
		wire.ResumeModeSteer,
		FormatInterruptSteer("direct steer"),
		auth.Caller{Identity: "platform-oncall@example.com"},
	); err != nil {
		t.Fatalf("ResumeWithContext (task check): %v", err)
	}
	drained := b.drainInboxFull()
	if len(drained.taskCallers) != 1 || drained.taskCallers[0] != "" {
		t.Errorf("ResumeWithContext must not record taskCaller (#1175 decision 6); got %v", drained.taskCallers)
	}

	var saw string
	for ev, err := range a.Run(context.Background(), "") {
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

	wantProxied := "- from platform-oncall@example.com (via sa:lookout-watch): " + FormatInterruptSteer("focus on node-3")
	if !strings.Contains(saw, wantProxied) {
		t.Errorf("proxied ResumeWithContext missing (via ...) label;\n got: %q\nwant substring: %q", saw, wantProxied)
	}
	wantDirect := "- from platform-oncall@example.com: " + FormatInterruptSteer("check pod logs")
	if !strings.Contains(saw, wantDirect) {
		t.Errorf("direct ResumeWithContext changed shape;\n got: %q\nwant substring: %q", saw, wantDirect)
	}
}
