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

// Package tools provides ADK-side helpers for wiring tools into the
// agent. Today it holds only the GateToolset wrapper that bridges
// permissions.Gate to ADK's tool.Toolset interface; consumer projects
// add their own tool implementations on top.
package tools

import (
	"encoding/json"
	"fmt"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	adktool "google.golang.org/adk/v2/tool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/permissions"
)

// runnableTool is the unexported ADK interface every callable tool
// satisfies. We re-declare it locally so we can both type-assert and
// implement against it for our gating wrapper.
type runnableTool interface {
	Declaration() *genai.FunctionDeclaration
	Run(ctx agent.Context, args any) (result map[string]any, err error)
}

// GateToolset wraps ts so every tool inside it goes through the
// permission gate before running. namespace is the policy bucket
// used for allow/deny matching ("mcp", "skill", etc.); a nil gate
// returns ts unchanged.
//
// Reuses the existing permission UX: in `ask` mode the same prompt
// surface is used; in `allow` mode the same allowlist patterns apply
// (now with `mcp:<tool>` / `skill:<tool>` keys); in `yolo` mode the
// call proceeds. The bash denylist does NOT apply to non-bash tools.
func GateToolset(ts adktool.Toolset, gate *permissions.Gate, namespace string) adktool.Toolset {
	if ts == nil || gate == nil {
		return ts
	}
	if isAlreadyGatedToolset(ts) {
		return ts
	}
	if namespace == "" {
		namespace = ts.Name()
	}
	if namespace == "" {
		namespace = "custom"
	}
	// The namespace IS the name planFirstDenial sees for every tool in
	// this toolset (Run below checks with gt.namespace), so registering
	// it is what lets record_plan report "mcp" as plan-gated instead of
	// staying silent about the surface that was actually blocked (#747).
	// Exempt namespaces — "skill" — are dropped by the gate.
	gate.RegisterPlanGatedTools(namespace)
	return &gatedToolset{inner: ts, gate: gate, namespace: namespace}
}

func isAlreadyGatedToolset(ts adktool.Toolset) bool {
	for cur := ts; cur != nil; {
		if _, ok := cur.(*gatedToolset); ok {
			return true
		}
		u, ok := cur.(interface{ UnwrapToolset() adktool.Toolset })
		if !ok {
			return false
		}
		cur = u.UnwrapToolset()
	}
	return false
}

// GateTool wraps a single tool so every invocation goes through gate
// under namespace. When namespace is empty, t.Name() is used as the
// policy bucket. A nil tool, nil gate, or already-gated tool returns t
// unchanged.
func GateTool(t adktool.Tool, gate *permissions.Gate, namespace string) adktool.Tool {
	if t == nil || gate == nil {
		return t
	}
	if _, already := t.(*gatedTool); already {
		return t
	}
	if namespace == "" {
		namespace = t.Name()
	}
	if IsReadOnlyTool(t) {
		gate.RegisterPlanGatedTools()
	} else {
		gate.RegisterPlanGatedTools(namespace)
	}
	return &gatedTool{inner: t, gate: gate, namespace: namespace}
}

// GateTools wraps every tool in ts with GateTool under namespace. When
// namespace is empty, each tool's own Name() is used as its policy
// bucket.
func GateTools(ts []adktool.Tool, gate *permissions.Gate, namespace string) []adktool.Tool {
	if len(ts) == 0 || gate == nil {
		return ts
	}
	out := make([]adktool.Tool, 0, len(ts))
	for _, t := range ts {
		out = append(out, GateTool(t, gate, namespace))
	}
	return out
}

type gatedToolset struct {
	inner     adktool.Toolset
	gate      *permissions.Gate
	namespace string
}

func (g *gatedToolset) Name() string { return g.inner.Name() }

func (g *gatedToolset) Tools(ctx agent.ReadonlyContext) ([]adktool.Tool, error) {
	upstream, err := g.inner.Tools(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]adktool.Tool, 0, len(upstream))
	for _, t := range upstream {
		if _, already := t.(*gatedTool); already {
			out = append(out, t)
			continue
		}
		out = append(out, &gatedTool{inner: t, gate: g.gate, namespace: g.namespace})
	}
	return out, nil
}

type gatedTool struct {
	inner     adktool.Tool
	gate      *permissions.Gate
	namespace string
}

func (gt *gatedTool) Name() string        { return gt.inner.Name() }
func (gt *gatedTool) Description() string { return gt.inner.Description() }
func (gt *gatedTool) IsLongRunning() bool { return gt.inner.IsLongRunning() }

// Unwrap returns the underlying tool wrapped by gt so direct runtime callers
// outside the LLM dispatch path (such as compose.runOwnBehalf for
// monitor.collect and monitor.ack) can peel the model-facing permission gate
// and any inner digest wrapper (#1467).
func (gt *gatedTool) Unwrap() adktool.Tool { return gt.inner }

// GateNamespace reports the permission policy bucket ("mcp", "skill", etc.)
// this wrapper uses when calling permissions.Gate.CheckToolCallWithArgs.
func (gt *gatedTool) GateNamespace() string { return gt.namespace }

// ReadOnlyHint forwards the wrapped tool's dispatch-class declaration
// (tools.ReadOnlyHinter, #460). Without this forward, a hint declared
// by an inner tool (e.g. an MCP readOnlyHint recovered off the wire
// in pkg/mcp) would be masked by the gate layer and the tool would
// fail safe to mutating — losing parallelism the server explicitly
// promised was safe.
func (gt *gatedTool) ReadOnlyHint() bool {
	return IsReadOnlyTool(gt.inner)
}

// Declaration delegates to the underlying tool when it's runnable.
// Returns nil for tools that don't expose a declaration (which the
// runner already handles).
func (gt *gatedTool) Declaration() *genai.FunctionDeclaration {
	if rn, ok := gt.inner.(runnableTool); ok {
		return rn.Declaration()
	}
	return nil
}

// ProcessRequest satisfies ADK's internal toolinternal.RequestProcessor
// interface so this wrapper survives ADK's request-preprocess pass
// (`internal/llminternal/base_flow.go` requires every tool in
// `f.Tools` to implement it). We pack `gt` (the wrapper) — not
// `gt.inner` — so ADK's call-back dispatch routes through the gate
// instead of bypassing it.
func (gt *gatedTool) ProcessRequest(ctx agent.Context, req *model.LLMRequest) error {
	return PackTool(req, gt)
}

// Run consults the gate before delegating to the underlying tool.
// The args are JSON-marshalled into a short summary so the user-facing
// prompt has context.
//
// The ADK runner's agent.Context embeds context.Context, so we
// thread it through to gate.CheckGeneric — that's how the per-request
// Caller (set by Agent.Run via auth.WithCaller) reaches the
// permission gate, the per-session prompter, the eventlog metadata
// extractor, and the SubagentSource path. Previously this used
// context.Background(), which silently stripped the Caller before
// gate enforcement — a multi-session correctness bug found by γ
// review. See docs/archive/multi-session-design.md.
func (gt *gatedTool) Run(ctx agent.Context, args any) (map[string]any, error) {
	rn, ok := gt.inner.(runnableTool)
	if !ok {
		return nil, fmt.Errorf("tools: gated tool %q is not runnable", gt.inner.Name())
	}
	// gt.gate.CheckGeneric internally honors any per-session sub-gate
	// stamped on ctx via permissions.WithSessionGate — see the
	// resolveSessionGate helper on *Gate. This is what makes
	// multi-session deployments route permission prompts to the
	// right per-session attach broker: tool wrappers are
	// constructed once at startup against the daemon-wide template
	// gate, but every check looks at ctx for an override.
	// CheckToolCall (not CheckGeneric) keys any DecisionAllowSessionTool
	// grant per underlying tool ("<namespace>/<tool>"), so trusting one
	// MCP tool for the session doesn't trust every MCP tool from every
	// server (#379). Policy allow/deny still matches on the namespace.
	//
	// Read-only tools take the CheckReadOnlyToolCall sibling, which
	// differs in exactly one way: plan-first doesn't gate it. The gate
	// can't work this out for itself here — the toolName it sees is the
	// namespace ("mcp"), never the underlying tool — so the wrapper,
	// which holds the live tool, has to classify and say so (#693).
	// IsReadOnlyTool is fail-safe mutating, so a toolset that declares
	// nothing gets exactly the pre-#693 behavior.
	//
	// The WithArgs forms hand the gate the full arguments as well as
	// the 200-byte summary, which is what lets ModeAuto's approver
	// judge an MCP or skill call at all (#1175 decision 3).
	check := gt.gate.CheckToolCallWithArgs
	if IsReadOnlyTool(gt.inner) {
		check = gt.gate.CheckReadOnlyToolCallWithArgs
	}
	if err := check(ctx, gt.namespace, gt.inner.Name(), summarizeRequest(gt.inner.Name(), args), callArgsForGate(args)); err != nil {
		return nil, err
	}
	return rn.Run(ctx, args)
}

// callArgsForGate is what the gate is told a toolset call's arguments
// are. ADK hands a tool the function call's Args map as-is, and a model
// calling a tool with no parameters usually sends none, so the map is
// nil and would encode as JSON null, which the gate reads as "no
// arguments held" and never puts to ModeAuto's approver. A call with
// no arguments is held whole by an empty object (#1175).
func callArgsForGate(args any) any {
	if m, ok := args.(map[string]any); args == nil || (ok && m == nil) {
		return map[string]any{}
	}
	return args
}

// SummarizeToolCall is the detail a gated toolset call (MCP, skills)
// puts to the permission gate: the tool name and its arguments as JSON,
// cut at 200 bytes. Exported for the auto-mode approver eval
// (internal/approvereval), which must build a call's detail exactly as
// production does: anything past the cut is visible to an approver only
// in the full arguments.
func SummarizeToolCall(name string, args any) string { return summarizeRequest(name, args) }

func summarizeRequest(name string, args any) string {
	if args == nil {
		return name
	}
	body, err := json.Marshal(args)
	if err != nil {
		return name
	}
	const max = 200
	if len(body) > max {
		body = append(body[:max], []byte("...")...)
	}
	return name + " " + string(body)
}
