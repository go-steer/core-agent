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

package tools

import (
	"context"
	"sync"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	adktool "google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

// Mutating-tool serialization (#460). ADK dispatches every tool call
// in a model response concurrently (one goroutine per call,
// llminternal's handleFunctionCalls); the prompt used to carry an
// edit-sequencing rule purely because the runtime didn't enforce
// anything. This file is the enforcement that retired that prompt
// text — the Claude Agent SDK pattern: read-only tools run
// concurrently, state-mutating tools run sequentially.
//
// The guarantee is MUTUAL EXCLUSION, not response-order: two
// mutating calls in one response never run concurrently (so parallel
// writes can no longer race and corrupt state), but the runtime does
// not reorder scheduler-arbitrary arrival into declaration order. A
// call that depends on another call's RESULT must still go in a
// later response — results are never visible within one response
// regardless — and CoreInstruction still states that fact.

// readOnlyBuiltins names the built-in tools that are safe to run
// concurrently with anything: they observe state without mutating
// it. Everything not listed — built-in or otherwise — defaults to
// MUTATING (fail-safe: a misclassified read-only tool merely loses
// some parallelism; a misclassified mutating tool loses the
// corruption guarantee).
//
// Deliberately excluded (i.e. classified mutating): bash (arbitrary
// commands), write_file / edit_file / delete_file, todo (list state),
// record_plan (gate state), sciontool_status (writes the sticky
// status file), spawn_agent / stop_agent (mutate the background-agent
// manager's state).
var readOnlyBuiltins = map[string]bool{
	"read_file":         true,
	"read_many_files":   true,
	"view_file_outline": true,
	"stat":              true,
	"list_dir":          true,
	"glob":              true,
	"grep":              true,
	"json_query":        true,
	"fetch_url":         true, // GET-only network read; no local state
	"retrieve_raw":      true, // CCR digest store read; no filesystem or external mutation (#1450)
	"agentic_read_file": true, // isolated read-only subtask (#1450)
	"agentic_fetch_url": true, // isolated read-only subtask (#1450)
	"agentic_grep":      true, // isolated read-only subtask (#1450)
	"agentic_research":  true, // isolated read-only subtask (#1450)
	// wait_and_verify only ever calls tools that are themselves
	// classified read-only (#648), so the waiter inherits the class.
	// Naming it here also gets the auto-continue classifier (#624)
	// right: an interrupted wait should NOT be reflexively re-issued —
	// restarting a five-minute poll the operator just interrupted is
	// the opposite of what they asked for.
	"wait_and_verify": true,
	// ask_user mutates nothing and blocks at HUMAN timescale — if it
	// held the mutation lock, one open question would stall every
	// edit in the same response for minutes (pre-#460 they ran
	// concurrently, and should keep doing so).
	"ask_user":         true,
	"vcs_capabilities": true,
	// vcs_clone is absent: replacing an existing checkout deletes a tree,
	// so it holds the mutation lock rather than interleave with a write
	// into that tree (#1490).
	"vcs_status":        true,
	"vcs_diff":          true,
	"vcs_log":           true,
	"vcs_proposal_view": true,
	"vcs_proposal_list": true,
	// recall_memory searches long-term memory and writes nothing (#948).
	"recall_memory": true,
}

// ReadOnlyHinter is the optional interface a tool implements to
// declare its own dispatch class — pkg/mcp satisfies it from the
// server-declared readOnlyHint annotation, and custom tools may too.
// Takes precedence over the builtin name table.
type ReadOnlyHinter interface {
	ReadOnlyHint() bool
}

// IsReadOnlyTool reports whether t may run concurrently with other
// tools. Order of authority: the tool's own ReadOnlyHinter
// declaration, then the builtin name table, then the fail-safe
// default: mutating.
func IsReadOnlyTool(t adktool.Tool) bool {
	if h, ok := t.(ReadOnlyHinter); ok {
		return h.ReadOnlyHint()
	}
	return readOnlyBuiltins[t.Name()]
}

// IsReadOnlyToolName reports whether a built-in tool NAME is classified
// read-only. It consults only the builtin name table — the sole
// classification available when all a caller holds is a recorded tool
// name rather than a live tool object (e.g. the auto-continue classifier
// reading interrupted calls back out of the eventlog, #624). It
// therefore CANNOT see a server-declared MCP readOnlyHint (that lives on
// the live tool object, not the name); an unknown or MCP-namespaced name
// returns false, the fail-safe (mutating) default — for auto-continue
// that means the continuation note keeps its re-issue nudge, the
// conservative direction.
func IsReadOnlyToolName(name string) bool {
	return readOnlyBuiltins[name]
}

// MutationSerializer is the shared lock one agent's mutating tools
// serialize on. One per agent — cross-agent serialization would
// couple unrelated sessions.
type MutationSerializer = sync.Mutex

// SerializeMutating wraps every mutating tool in ts so its Run holds
// mu until it returns or releases it early via ReleaseMutationLock(ctx)
// (#460, #1563); read-only tools pass through untouched and keep
// dispatching concurrently. Wrap ALL of one agent's tools with ONE
// serializer.
func SerializeMutating(ts []adktool.Tool, mu *MutationSerializer) []adktool.Tool {
	out := make([]adktool.Tool, len(ts))
	for i, t := range ts {
		out[i] = serializeOne(t, mu)
	}
	return out
}

// SerializeMutatingToolset wraps a toolset so every mutating tool it
// yields serializes on mu (with early release via ReleaseMutationLock).
// Tools resolve lazily (MCP toolsets fetch on demand), so classification
// happens per Tools() call — which is also when a server's readOnlyHint
// has just come off the wire.
func SerializeMutatingToolset(ts adktool.Toolset, mu *MutationSerializer) adktool.Toolset {
	if ts == nil {
		return nil
	}
	return &serializedToolset{inner: ts, mu: mu}
}

type serializedToolset struct {
	inner adktool.Toolset
	mu    *MutationSerializer
}

func (s *serializedToolset) Name() string { return s.inner.Name() }

func (s *serializedToolset) Tools(ctx agent.ReadonlyContext) ([]adktool.Tool, error) {
	upstream, err := s.inner.Tools(ctx)
	if err != nil {
		return nil, err
	}
	return SerializeMutating(upstream, s.mu), nil
}

func serializeOne(t adktool.Tool, mu *MutationSerializer) adktool.Tool {
	if t == nil || IsReadOnlyTool(t) {
		return t
	}
	if _, ok := t.(runnableTool); !ok {
		// Not a callable tool shape we can wrap (same posture as the
		// gate wrapper): pass through rather than break registration.
		return t
	}
	return &serializedTool{inner: t, mu: mu}
}

// serializedTool holds the agent's mutation lock across Run unless the
// tool releases it early via ReleaseMutationLock(ctx) (#1563). Same
// wrapping shape as gatedTool.
type serializedTool struct {
	inner adktool.Tool
	mu    *MutationSerializer
}

type mutationLockReleaseKey struct{}

// ReleaseMutationLock releases the per-agent mutation lock held for the
// currently executing tool call, if any (#1563). Calling it more than
// once, concurrently, or on a nil or unlocked context is a safe no-op;
// the serializer's deferred unlock becomes a no-op once released.
//
// Tools that serialize their launch step but block afterward on work
// that cannot touch the parent's shared working tree (such as
// spawn_agent {wait: true} for a read-only, worktree-isolated, or
// remote child) call this after launching and before waiting so sibling
// calls in the same model response can proceed concurrently.
func ReleaseMutationLock(ctx context.Context) {
	if ctx == nil {
		return
	}
	if release, ok := ctx.Value(mutationLockReleaseKey{}).(func()); ok && release != nil {
		release()
	}
}

// WithoutMutationLock returns a derived context with any active
// mutation-lock release hook cleared, so a spawned child agent,
// remote spawner, or background goroutine inheriting ctx's values
// cannot accidentally release the caller's mutation lock (#1563).
// When ctx implements agent.Context or agent.InvocationContext, the
// returned context preserves that interface type-assertability while
// masking the mutation-lock key.
func WithoutMutationLock(ctx context.Context) context.Context {
	if ctx == nil {
		return nil
	}
	if actx, ok := ctx.(agent.Context); ok {
		return releaseLockToolContext{Context: actx, release: nil}
	}
	if ictx, ok := ctx.(agent.InvocationContext); ok {
		return releaseLockInvocationContext{InvocationContext: ictx, release: nil}
	}
	return context.WithValue(ctx, mutationLockReleaseKey{}, (func())(nil))
}

// releaseLockToolContext wraps an agent.Context to attach (or mask)
// the current serialized call's once-guarded unlock hook without calling
// WithAgentContext (which ADK's toolContextWrapper rejects and returns
// nil for). Every context-producing method on agent.Context and
// agent.InvocationContext is overridden to re-wrap its non-nil result
// so derived contexts cannot drop the hook or bypass a nil mask (#1563).
type releaseLockToolContext struct {
	agent.Context
	release func()
}

func wrapReleaseLockToolContext(next agent.Context, release func()) agent.Context {
	if next == nil {
		return nil
	}
	return releaseLockToolContext{Context: next, release: release}
}

func wrapReleaseLockInvocationContext(next agent.InvocationContext, release func()) agent.InvocationContext {
	if next == nil {
		return nil
	}
	if ac, ok := next.(agent.Context); ok {
		return releaseLockToolContext{Context: ac, release: release}
	}
	return releaseLockInvocationContext{InvocationContext: next, release: release}
}

func (c releaseLockToolContext) Value(key any) any {
	if key == (mutationLockReleaseKey{}) {
		return c.release
	}
	if c.Context == nil {
		return nil
	}
	return c.Context.Value(key)
}

func (c releaseLockToolContext) WithAgentContext(ctx context.Context) agent.Context {
	if c.Context == nil {
		return nil
	}
	return wrapReleaseLockToolContext(c.Context.WithAgentContext(ctx), c.release)
}

func (c releaseLockToolContext) WithAgentTimeout(timeout time.Duration) (agent.Context, context.CancelFunc) {
	if c.Context == nil {
		return nil, nil
	}
	next, cancel := c.Context.WithAgentTimeout(timeout)
	return wrapReleaseLockToolContext(next, c.release), cancel
}

func (c releaseLockToolContext) WithAgentCancel() (agent.Context, context.CancelFunc) {
	if c.Context == nil {
		return nil, nil
	}
	next, cancel := c.Context.WithAgentCancel()
	return wrapReleaseLockToolContext(next, c.release), cancel
}

func (c releaseLockToolContext) WithDelta(d *agent.CommonContextDelta) agent.Context {
	if c.Context == nil {
		return nil
	}
	return wrapReleaseLockToolContext(c.Context.WithDelta(d), c.release)
}

func (c releaseLockToolContext) WithContext(ctx context.Context) agent.InvocationContext {
	if c.Context == nil {
		return nil
	}
	return wrapReleaseLockInvocationContext(c.Context.WithContext(ctx), c.release)
}

func (c releaseLockToolContext) WithICDelta(d *agent.InvocationContextDelta) agent.InvocationContext {
	if c.Context == nil {
		return nil
	}
	return wrapReleaseLockInvocationContext(c.Context.WithICDelta(d), c.release)
}

type releaseLockInvocationContext struct {
	agent.InvocationContext
	release func()
}

func (c releaseLockInvocationContext) Value(key any) any {
	if key == (mutationLockReleaseKey{}) {
		return c.release
	}
	if c.InvocationContext == nil {
		return nil
	}
	return c.InvocationContext.Value(key)
}

func (c releaseLockInvocationContext) WithContext(ctx context.Context) agent.InvocationContext {
	if c.InvocationContext == nil {
		return nil
	}
	return wrapReleaseLockInvocationContext(c.InvocationContext.WithContext(ctx), c.release)
}

func (c releaseLockInvocationContext) WithICDelta(d *agent.InvocationContextDelta) agent.InvocationContext {
	if c.InvocationContext == nil {
		return nil
	}
	return wrapReleaseLockInvocationContext(c.InvocationContext.WithICDelta(d), c.release)
}

func (st *serializedTool) Name() string         { return st.inner.Name() }
func (st *serializedTool) Description() string  { return st.inner.Description() }
func (st *serializedTool) IsLongRunning() bool  { return st.inner.IsLongRunning() }
func (st *serializedTool) Unwrap() adktool.Tool { return st.inner }

func (st *serializedTool) Declaration() *genai.FunctionDeclaration {
	if rn, ok := st.inner.(runnableTool); ok {
		return rn.Declaration()
	}
	return nil
}

// ProcessRequest satisfies ADK's internal toolinternal.RequestProcessor
// interface (ADK requires every tool in f.Tools to implement it) and
// packs st — the wrapper — so dispatch routes through the serializer
// instead of bypassing it. Same shape as gatedTool.ProcessRequest.
func (st *serializedTool) ProcessRequest(ctx agent.Context, req *model.LLMRequest) error {
	return PackTool(req, st)
}

func (st *serializedTool) Run(ctx agent.Context, args any) (map[string]any, error) {
	rn, ok := st.inner.(runnableTool)
	if !ok {
		return nil, nil
	}
	st.mu.Lock()
	var unlockOnce sync.Once
	release := func() {
		unlockOnce.Do(st.mu.Unlock)
	}
	defer release()
	runCtx := ctx
	if ctx != nil {
		runCtx = releaseLockToolContext{Context: ctx, release: release}
	}
	return rn.Run(runCtx, args)
}
