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

package permissions

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestGateRefusalsCarryASentinel pins the class of each refusal the gate
// raises on its own, without a prompt: path scope, plan mode and plan-first.
// read_file is plan-exempt, so plan-first is pinned on a mutating call.
// A caller that classes a denied call (a harness counting refusals apart
// from other failures) matches these with errors.Is. Each case also pins the
// sentence, which is what the model reads and must not change.
func TestGateRefusalsCarryASentinel(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	other := filepath.Join(t.TempDir(), "x.txt")
	scope, err := NewPathScope(root, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	for _, tc := range []struct {
		name  string
		check func() error
		want  error
		text  string
	}{
		{
			name: "out-of-scope read in allow mode",
			check: func() error {
				return New(Options{Mode: ModeAllow, Scope: scope}).CheckFileRead(ctx, "read_file", other)
			},
			want: ErrOutsideScope,
			text: fmt.Sprintf("read_file denied: path %q is outside scope and 'allow' mode does not prompt", other),
		},
		{
			name: "out-of-scope read in plan mode",
			check: func() error {
				return New(Options{Mode: ModePlan, Scope: scope}).CheckFileRead(ctx, "read_file", other)
			},
			want: ErrPlanMode,
			text: fmt.Sprintf("read_file denied: tool execution disabled in 'plan' mode (path %q)", other),
		},
		{
			name: "mutating call before record_plan",
			check: func() error {
				return New(Options{Mode: ModeAsk, RequirePlanArtifact: true}).CheckMutatingToolCall(ctx, "deploy", "restart deploy/api")
			},
			want: ErrPlanRequired,
			text: "deploy denied: plan-first mode requires record_plan to be called before any mutating tool. Call record_plan(plan: <your-markdown-plan>) first, then retry",
		},
		{
			name: "generic call in plan mode",
			check: func() error {
				return New(Options{Mode: ModePlan}).CheckGeneric(ctx, "deploy", "restart deploy/api")
			},
			want: ErrPlanMode,
			text: "deploy denied: tool execution disabled in 'plan' mode — cycle the permission chip (Shift+Tab) to leave plan mode",
		},
		{
			name: "policy check in plan mode",
			check: func() error {
				return New(Options{Mode: ModePlan}).CheckPolicyDeny(ctx, "vcs_proposal_view", "1")
			},
			want: ErrPlanMode,
			text: "vcs_proposal_view denied: tool execution disabled in 'plan' mode — cycle the permission chip (Shift+Tab) to leave plan mode",
		},
		{
			name: "mutating call in plan mode",
			check: func() error {
				return New(Options{Mode: ModePlan}).CheckMutatingToolCall(ctx, "deploy", "restart deploy/api")
			},
			want: ErrPlanMode,
			text: `deploy denied: tool execution disabled in 'plan' mode ("restart deploy/api")`,
		},
		{
			name: "out-of-scope mutating write in allow mode",
			check: func() error {
				return New(Options{Mode: ModeAllow, Scope: scope}).CheckMutatingToolCallWithArgs(ctx, "write_file", other, map[string]any{"path": other})
			},
			want: ErrOutsideScope,
			text: fmt.Sprintf("write_file denied: path %q is outside scope and current mode does not prompt", other),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.check()
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want one matching %v", err, tc.want)
			}
			if err.Error() != tc.text {
				t.Errorf("text changed:\n got %q\nwant %q", err.Error(), tc.text)
			}
			if IsRepeatRefusal(err) {
				t.Errorf("first refusal unexpectedly matched IsRepeatRefusal: %v", err)
			}
			for _, other := range []error{ErrOutsideScope, ErrPlanMode, ErrPlanRequired} {
				if other != tc.want && errors.Is(err, other) {
					t.Errorf("err also matches %v", other)
				}
			}
		})
	}
}

// TestDeniesAndTheirRepeatsCarryTheSameSentinel pins that a refusal and
// its in-turn repeat class the same way. The repeat is a different
// sentence ("not attempted: ...") reached without asking anybody, and a
// caller counting refusals would otherwise count the first call refused
// and the retry as some other failure.
func TestDeniesAndTheirRepeatsCarryTheSameSentinel(t *testing.T) {
	t.Parallel()

	t.Run("operator deny of an out-of-scope read", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		other := filepath.Join(t.TempDir(), "x.txt")
		scope, err := NewPathScope(root, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		g := New(Options{Mode: ModeAsk, Scope: scope, Prompter: &fakePrompter{decision: DecisionDeny}})
		ctx := context.Background()
		for i, label := range []string{"first", "repeat"} {
			err := g.CheckFileRead(ctx, "read_file", other)
			if !errors.Is(err, ErrDeniedByUser) {
				t.Fatalf("%s call: err = %v, want one matching %v", label, err, ErrDeniedByUser)
			}
			if got, want := IsRepeatRefusal(err), i == 1; got != want {
				t.Errorf("%s call: IsRepeatRefusal = %v, want %v", label, got, want)
			}
			if i == 1 && !strings.Contains(err.Error(), "not attempted") {
				t.Errorf("repeat was asked again: %v", err)
			}
		}
	})

	t.Run("operator deny of a control-plane write", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		cpFile := filepath.Join(root, "AGENTS.md")
		scope, err := NewPathScope(root, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		g := New(Options{Mode: ModeAsk, Scope: scope, Prompter: &fakePrompter{decision: DecisionDeny}})
		ctx := context.Background()
		for i, label := range []string{"first", "repeat"} {
			err := g.CheckFileWrite(ctx, "write_file", cpFile)
			if !errors.Is(err, ErrDeniedByUser) {
				t.Fatalf("%s call: err = %v, want one matching %v", label, err, ErrDeniedByUser)
			}
			if got, want := IsRepeatRefusal(err), i == 1; got != want {
				t.Errorf("%s call: IsRepeatRefusal = %v, want %v", label, got, want)
			}
			if i == 1 && !strings.Contains(err.Error(), "not attempted") {
				t.Errorf("repeat was asked again: %v", err)
			}
		}
	})

	t.Run("RecordMutationVerdict deny", func(t *testing.T) {
		t.Parallel()
		g := New(Options{Mode: ModeAsk})
		err := g.RecordMutationVerdict(context.Background(), "deploy", "restart deploy/api", DecisionDeny)
		if !errors.Is(err, ErrDeniedByUser) {
			t.Fatalf("err = %v, want one matching %v", err, ErrDeniedByUser)
		}
		if IsRepeatRefusal(err) {
			t.Errorf("RecordMutationVerdict deny unexpectedly matched IsRepeatRefusal")
		}
		want := `deploy denied by operator: "restart deploy/api"`
		if err.Error() != want {
			t.Errorf("text changed:\n got %q\nwant %q", err.Error(), want)
		}
	})

	t.Run("approver deny", func(t *testing.T) {
		t.Parallel()
		a := &stubApprover{verdict: Verdict{Outcome: VerdictDeny, Reason: "no", Model: "m"}}
		g := autoGate(t, a, &fakePrompter{decision: DecisionAllowOnce}, nil)
		ctx, _ := taskCtx()
		for i, label := range []string{"first", "repeat"} {
			err := bashCall(ctx, g, testCmd, testArgs)
			if !errors.Is(err, ErrDeniedByApprover) {
				t.Fatalf("%s call: err = %v, want one matching %v", label, err, ErrDeniedByApprover)
			}
			if got, want := IsRepeatRefusal(err), i == 1; got != want {
				t.Errorf("%s call: IsRepeatRefusal = %v, want %v", label, got, want)
			}
			if errors.Is(err, ErrDeniedByUser) {
				t.Errorf("%s call: an approver deny matches the operator's sentinel: %v", label, err)
			}
			if i == 1 && a.n() != 1 {
				t.Errorf("approver asked %d times, want 1", a.n())
			}
		}
	})

	// Every repeat kind carries the sentinel of the refusal that armed it
	// and is recognized by IsRepeatRefusal (including through wrapping).
	for kind, want := range map[refusalKind]error{
		refusedByDeny:        ErrDeniedByUser,
		refusedByExpiry:      ErrPromptExpired,
		refusedByApprover:    ErrDeniedByApprover,
		refusedNoPerson:      ErrNoPrompter,
		refusedNoPersonAsked: ErrEscalationRefused,
	} {
		err := repeatRefusalError(kind, "bash", "ls")
		if !errors.Is(err, want) {
			t.Errorf("repeat of kind %d: err = %v, want one matching %v", kind, err, want)
		}
		if !IsRepeatRefusal(err) {
			t.Errorf("repeat of kind %d: IsRepeatRefusal = false, want true", kind)
		}
		if !IsRepeatRefusal(fmt.Errorf("wrapped: %w", err)) {
			t.Errorf("wrapped repeat of kind %d: IsRepeatRefusal = false, want true", kind)
		}
		nonRepeat := denial(ErrPlanMode, "first refusal")
		if !IsRepeatRefusal(errors.Join(nonRepeat, err)) {
			t.Errorf("errors.Join(nonRepeat, repeat %d): IsRepeatRefusal = false, want true", kind)
		}
		if !IsRepeatRefusal(errors.Join(err, nonRepeat)) {
			t.Errorf("errors.Join(repeat %d, nonRepeat): IsRepeatRefusal = false, want true", kind)
		}
	}
}
