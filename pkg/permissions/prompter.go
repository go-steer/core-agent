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
	"encoding/json"
	"errors"
)

// Decision is the user's choice in an interactive permission prompt.
type Decision int

const (
	DecisionDeny             Decision = iota // reject this call
	DecisionAllowOnce                        // allow this call, ask again next time
	DecisionAllowSession                     // allow this exact request for the rest of the session
	DecisionAllowSessionVerb                 // allow every bash command starting with this verb for the session (e.g. all "git *")
	DecisionAllowSessionTool                 // allow EVERY call to this tool for the rest of the session, regardless of args
	DecisionAllowAlways                      // persist a permanent allowlist entry, then allow
)

// String renders Decision for diagnostics.
func (d Decision) String() string {
	switch d {
	case DecisionDeny:
		return "deny"
	case DecisionAllowOnce:
		return "allow-once"
	case DecisionAllowSession:
		return "allow-session"
	case DecisionAllowSessionVerb:
		return "allow-session-verb"
	case DecisionAllowSessionTool:
		return "allow-session-tool"
	case DecisionAllowAlways:
		return "allow-always"
	default:
		return "?"
	}
}

// PromptKind classifies what the gate is asking the user about.
type PromptKind int

const (
	PromptKindBash      PromptKind = iota // mutating shell command
	PromptKindFileWrite                   // file write/edit/create
	PromptKindPathScope                   // file access outside the in-scope roots
	PromptKindGeneric                     // anything else

	// PromptKindControlPlaneWrite is an ELEVATED prompt for writes to
	// privilege-bearing control-plane files (controlplane.go; #378,
	// #1354). Unlike every other kind, it is never satisfied by mode
	// (yolo/acceptEdits), session/verb/tool grants, allowlist entries,
	// or built-in bundles — only an explicit interactive approval
	// passes, and with no prompter available the gate denies. See
	// Gate.CheckFileWrite.
	PromptKindControlPlaneWrite
)

// PromptRequest carries everything the host needs to render a prompt.
//
// The persistence target — what would be written to .agents/config.json
// if the user picks DecisionAllowAlways — is held in PersistKey/PersistTool
// so the prompter doesn't have to re-derive it from Detail.
type PromptRequest struct {
	Kind        PromptKind
	ToolName    string
	Detail      string // user-facing description (the bash command, the file path, etc.)
	PersistTool string // tool name to use when adding to allowlist (e.g. "bash")
	PersistKey  string // pattern to add to allowlist

	// SessionToolKey is the key under which a DecisionAllowSessionTool
	// grant is remembered (and later checked). For most tools this is
	// just the tool name, but for namespaced toolsets (MCP, skills) it
	// is per-underlying-tool ("<namespace>/<tool>") so approving one
	// MCP tool does not silently trust every tool from every MCP
	// server (#379). Empty falls back to ToolName.
	SessionToolKey string

	// Verb, when populated, is the first whitespace-separated token of
	// a bash command (e.g. "git" for "git push origin main"). The TUI
	// modal uses this to offer DecisionAllowSessionVerb — broaden to
	// every command starting with this verb for the rest of the
	// session. Empty when the gate couldn't safely extract a verb
	// (path scripts, quoted commands, non-bash prompts); the modal
	// suppresses the [v] option in that case.
	Verb string

	// Source identifies the agent context the request originated
	// from when it isn't the top-level parent agent. Empty for the
	// parent's own tool calls; populated (e.g. "watch-prod-cluster")
	// when a background subagent's tool call triggered the prompt.
	// Prompters that surface it to the user help the human know which
	// agent they're approving for — the gate populates this from the
	// SubagentSourceFromContext context value the spawn machinery
	// stamps on each subagent's ctx.
	Source string

	// Access is the file operation being requested when Kind ==
	// PromptKindPathScope (AccessRead or AccessWrite). The
	// DecisionAllowAlways branch uses it to persist the matching
	// access bit on the new PathScope entry — granting rw via the
	// prompt requires two approvals (one for each op) instead of a
	// blanket grant the operator didn't explicitly choose. Zero
	// (AccessNone) for non-path-scope prompts.
	Access Access

	// Args is the call's full, untruncated arguments as JSON, when the
	// call site has them. Detail is a summary and is cut short for
	// namespaced tools, so in ModeAuto a request without Args never
	// reaches the approver (#1175): a call site nobody updated fails
	// closed, to a person.
	Args json.RawMessage

	// ApproverModel is set when ModeAuto's approver model was asked
	// about this call and passed it to a person; ApproverReason is its
	// stated reason, when it gave one that was used. The reason is
	// model output the call's own arguments can steer, so a prompter
	// shows it quoted as the approver's words. On such a prompt the
	// gate applies any allow as DecisionAllowOnce, so prompters should
	// offer only once and deny (#1175 decision 11).
	ApproverModel  string
	ApproverReason string

	// Ineligible is why ModeAuto's approver was not asked about this
	// call, when the gate decided that in code (not on the eligible
	// list, not one simple command, a path-scope prompt, ...). Empty
	// outside ModeAuto and when the approver was asked. Unlike
	// ApproverReason it is the gate's own text, not model output.
	Ineligible string

	// approverFailed is set when the approver was asked and produced no
	// usable answer (an error, an unknown verdict, a deny without a
	// reason). The call then goes to a person like a pass-on, but a
	// refusal must not say the approver passed it on, and must not arm
	// the turn's refusal memory: a retry may find the approver working.
	approverFailed bool
}

// subagentSourceKey is the unexported context-value type used to
// carry a subagent's source label through to the permission gate
// without coupling the agent package to permissions internals.
type subagentSourceKey struct{}

// WithSubagentSource returns ctx tagged with name as the originating
// subagent's identifier. Called by the BackgroundAgentManager when a
// subagent runs; read by the gate when constructing PromptRequest
// values so the prompter can show "[name] tool wants to ..." in its
// heading.
func WithSubagentSource(ctx context.Context, name string) context.Context {
	if name == "" {
		return ctx
	}
	return context.WithValue(ctx, subagentSourceKey{}, name)
}

// SubagentSourceFromContext returns the subagent source name a prior
// WithSubagentSource call stamped onto ctx. Empty when none was set
// (the parent agent's own tool calls).
func SubagentSourceFromContext(ctx context.Context) string {
	v, _ := ctx.Value(subagentSourceKey{}).(string)
	return v
}

// Prompter is implemented by hosts that can interact with the user.
// Headless callers may pass nil; the gate treats a nil prompter as
// "no interactive path available".
type Prompter interface {
	AskApproval(ctx context.Context, req PromptRequest) (Decision, error)
}

// Approval is the outcome of one interactive prompt: what the
// operator chose, and — when the prompter is in a position to know —
// who chose it.
//
// A struct rather than a second return value so that a later field
// (the auth source, a decision timestamp) is an additive change
// instead of another signature break for every implementation.
type Approval struct {
	Decision Decision

	// By is the identity of the principal that answered the prompt,
	// or empty when the prompter can't attribute the answer.
	//
	// Load-bearing invariant: By is only ever a principal the answering
	// host VERIFIED. It is never a name the responder claimed for
	// itself — an audit line that repeats an unverified assertion is
	// worse than one that admits it doesn't know, because it reads
	// exactly like one that does. So "" is a normal, expected value:
	// a single operator at a local terminal has no identity to
	// attribute, and neither does an anonymous daemon.
	By string

	// Reason is what the answerer said about a deny, or "" when they
	// said nothing (#1165). The gate puts it in the error the tool call
	// returns, so the model reads the objection instead of guessing at
	// it. It is ignored on every other decision: an approval needs no
	// explanation, and one would be read as an instruction attached to
	// the call it just authorized.
	//
	// Unlike By, Reason is not verified and does not need to be. It is
	// the operator's words about their own decision, and it is quoted
	// to the model as exactly that.
	Reason string
}

// AttributingPrompter is the optional extension of Prompter for hosts
// that know which principal answered — a daemon serving
// POST /perms/respond behind authenticated callers, where the answer
// may come from a relay acting for a named human rather than from the
// person at the terminal.
//
// Optional rather than folded into Prompter because Prompter is public
// API and most implementations (stdin, a local TUI) have exactly one
// possible answerer and nothing to add. The gate type-asserts for it
// and falls back to plain AskApproval.
//
// A Prompter that WRAPS another one (see Serialize) must implement
// this and forward, or it hides the capability of everything it wraps.
type AttributingPrompter interface {
	Prompter
	AskApprovalAttributed(ctx context.Context, req PromptRequest) (Approval, error)
}

// askApproval runs a prompt through p, preferring the attributed form
// when p supports it. Central so no call site can forget the
// type-assertion and silently lose the approver.
func askApproval(ctx context.Context, p Prompter, req PromptRequest) (Approval, error) {
	if ap, ok := p.(AttributingPrompter); ok {
		return ap.AskApprovalAttributed(ctx, req)
	}
	d, err := p.AskApproval(ctx, req)
	return Approval{Decision: d}, err
}

// ErrNoPrompter is returned when the gate would prompt but no prompter
// is configured (e.g. headless mode without an explicit allowlist).
var ErrNoPrompter = errors.New("permissions: interactive approval required but no prompter is configured")

// ErrPromptUndelivered is returned when a live approval prompt reached no
// attached subscriber (for example, the last /perms/stream subscriber detached
// before fan-out or every registered subscriber's buffer was full) on a call
// that requires live delivery rather than blocking indefinitely.
var ErrPromptUndelivered = errors.New("permissions: live approval prompt reached no subscriber")

type requireLiveDeliveryKey struct{}

// WithRequireLiveDelivery marks ctx so a subscriber-backed PromptBroker fails
// fast with ErrPromptUndelivered instead of blocking when fan-out delivers
// zero frames. Used by the durable write gate so unattended or detached live
// prompts fall back to durable confirmation parking.
func WithRequireLiveDelivery(ctx context.Context) context.Context {
	return context.WithValue(ctx, requireLiveDeliveryKey{}, true)
}

// RequireLiveDeliveryFromContext reports whether ctx requests fail-fast
// zero-delivery behavior from a subscriber-backed PromptBroker.
func RequireLiveDeliveryFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(requireLiveDeliveryKey{}).(bool)
	return v
}

// ErrPromptExpired is returned when a prompt went unanswered for longer
// than the gate's configured approval timeout. The action was NOT
// taken.
//
// It is deliberately a different sentinel from context.DeadlineExceeded
// and from context.Canceled, because for an operator the three are
// three different events and only one of them is about them: the turn
// was cancelled (somebody pressed stop), the turn hit an unrelated
// deadline, or *nobody answered in time*. Only the last one means "your
// approval channel is not being watched", which is the fault an
// unattended deployment needs to hear about.
//
// It is also what the gate passes as the context cause on the derived
// prompt context, so a Prompter that wants to distinguish an expiry
// from a cancellation can read context.Cause without the gate having to
// grow a second interface. attach.PromptBroker does exactly that, so
// that an operator who answers too late is told their answer arrived
// after the deadline rather than that their request id does not exist.
var ErrPromptExpired = errors.New("permissions: approval request expired with no answer; the action was not taken")

// ErrControlPlaneWrite wraps denials of writes to privilege-bearing
// control-plane files (controlplane.go; #378, #1354) when no
// interactive prompter is available to elevate. Exposed as a sentinel
// so callers can distinguish it from an ordinary out-of-scope denial.
var ErrControlPlaneWrite = errors.New("permissions: control-plane write requires interactive approval")
