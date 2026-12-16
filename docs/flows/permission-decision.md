# Flow: a permission decision

**Sign-off (draft — awaiting maintainer verification):** checked against `bb7822c4` (replace with `**Signed off:** @mastersingh24, YYYY-MM-DD, <short-sha>` on review).

This walkthrough traces how a tool call is authorized or refused, including the interface inversion that keeps `pkg/permissions` free of `pkg/approver`, `pkg/models`, and ADK imports.

## 1. Gate construction and cross-package approver wiring

`cmd/core-agent` (or an embedder) builds a process-wide template gate and derives per-session sub-gates from it:

1. `permissions.FromConfig` merges built-in allow bundles (`permissions.ResolveBuiltinAllow`) with config allow/deny rules into `permissions.NewPolicy`, constructs `permissions.PathScope` (`permissions.NewPathScopeFromEntries`), validates that `permissions.ModeAuto` has an approval timeout, calls `permissions.New`, protects credential files (`permissions.Gate.ProtectCredentialFiles`), and applies `permissions.Gate.SetToolClasses`.
2. `cmd/core-agent` attaches `&permissions.ConfigGrantStore` via `permissions.Gate.SetGrantStore` and sets the mutating mode via `permissions.Gate.SetMutatingMode` using `approval.MutatingModeForConfig`.
3. **Approver inversion:** `pkg/permissions` declares the `permissions.Approver` interface (`Judge`) and **never imports `pkg/approver` or `pkg/models`**. `cmd/core-agent` constructs `*approver.Approver` via `approver.FromConfig` (which calls `approver.New` and resolves a model through `models.Provider.Model`) and installs it on the template gate with `permissions.Gate.SetApprover`.
4. **Per-session derivation:** Each session derives a child gate via `permissions.Gate.DeriveForSession`, sharing the daemon-wide policy, path scope, and approver while isolating per-session mode, session grants, plan state, and `permissions.Prompter`. `agent.Agent.Run` stamps that sub-gate onto the turn context with `permissions.WithSessionGate`; every `Check*` method resolves it first via `permissions.Gate.ResolveSessionGate` (`permissions.SessionGateFromContext`).

## 2. Durable write-gate plugin (optional, before tool execution)

When `compose.BuildDurableGateOptions` wires `approval.New` (`approval.PluginName`) via `agent.WithPlugins`, ADK runs its `BeforeToolCallback` ahead of the tool handler:

- If the tool is classified as mutating (`permissions.Gate.ToolClass`, `permissions.DefaultToolClass`, `permissions.MCPToolClass`, and `compose.BuildEffectPredicate`), the plugin checks for an existing operator confirmation or resolves `approval.OnMutation`:
  - `approval.OnMutationRequireApproval`: runs `permissions.Gate.CheckMutatingToolCallWithArgs` (plan-first, deny policy, `permissions.ModePlan`) and parks via ADK confirmation, emitting `approval.ParkNotice` and recording decisions in `eventlog.DecisionStore`.
  - `approval.OnMutationDefer`: calls `permissions.Gate.CheckDeferredMutatingCall` to delegate to the live `permissions.Gate`, falling back to parking if `permissions.ErrNoPrompter` or `permissions.ErrPromptUndelivered` occurs.
  - `approval.OnMutationApply`: verifies policy via `permissions.Gate.CheckMutatingToolCallWithArgs` and grants a single-call authorization token (`permissions.Gate.AuthorizeMutationCall`, revoked via `permissions.Gate.RevokeMutationCall` after the call).

## 3. Tool call entry in `pkg/tools`

Every tool passes through `permissions.Gate` before touching external state:

- **Built-ins (`tools.Build`):**
  - `bash` calls `permissions.Gate.CheckBashWithArgs` (and `permissions.Gate.BashSearchNotice` / `permissions.Gate.WrapBashCommand`).
  - Read-only file/search tools call `permissions.Gate.CheckFileRead`.
  - Mutating file tools call `permissions.Gate.CheckFileWriteWithArgs`.
  - `fetch_url` (`tools.NewFetchURLTool`) calls `permissions.Gate.CheckGenericWithArgs` before running URL allowlist and SSRF checks inside `pkg/tools`.
  - `record_plan` (`tools.RecordPlan`) writes the plan artifact and calls `permissions.Gate.MarkPlanRecordedOnce` to unblock mutating tools.
- **External / namespaced toolsets (MCP, skills, custom):** Wrapped by `tools.GateToolset` (or `tools.GateTool` / `tools.GateTools`), which calls `permissions.Gate.RegisterPlanGatedTools` and routes each invocation to `permissions.Gate.CheckReadOnlyToolCallWithArgs` when `tools.IsReadOnlyTool` is true, or `permissions.Gate.CheckToolCallWithArgs` otherwise.

## 4. Pre-mode security checks inside `permissions.Gate`

Before checking permission modes, `permissions.Gate` enforces non-overridable invariants:

- **Credential-file and bash denylist:** Rejects protected credential paths and `permissions.IsBashDenied` commands unconditionally, plus sandbox checks and `permissions.SearchShapedCommand` when bash-search enforcement is active.
- **Control-plane writes:** On file writes, `permissions.ResolvePath` checks `.agents/` config/skills/subagents/env files, `AGENTS.md`/`CLAUDE.md`/`GEMINI.md`, `.git/**`, and the approver's instructions file. Matches bypass `permissions.ModeYolo`, `permissions.ModeAcceptEdits`, allowlists, session grants, and the model approver, requiring a fresh interactive `permissions.PromptKindControlPlaneWrite` confirmation every time (or failing with `permissions.ErrControlPlaneWrite`).
- **Path scope and worktree:** Checks `permissions.PathScope.AccessFor` (`permissions.AccessRead` / `permissions.AccessWrite`) and isolated worktree boundaries; out-of-scope accesses route to a path-scope prompt.
- **Plan-first gate:** When `plan_mode: "required"` is active and `!permissions.Gate.IsPlanRecorded()`, every non-read-only, non-exempt tool is denied—even under `permissions.ModeYolo`—until `record_plan` calls `permissions.Gate.MarkPlanRecordedOnce` (re-armed by `permissions.Gate.ClearPlanRecorded`).

## 5. Policy, session grants, and mode dispatch

1. **Layered policy:** Evaluates process and session policies. `permissions.OutcomeDeny` refuses immediately; `permissions.OutcomeAllow` permits immediately.
2. **Pre-authorized token and session grants:** Permits if `AuthorizeMutationCall` authorized this call or if an in-session tool/verb/exact grant matches.
3. **Mode dispatch (`permissions.Gate.Mode`):**
   - `permissions.ModeYolo`: allows immediately (subject to sandbox containment).
   - `permissions.ModeAllow`: refuses anything not matched by policy (never prompts).
   - `permissions.ModePlan`: refuses all tool execution.
   - `permissions.ModeAcceptEdits`: auto-allows `permissions.PromptKindFileWrite`; falls through to prompt for bash, MCP/generic, and out-of-scope reads.
   - `permissions.ModeAsk` and `permissions.ModeAuto`: enter the prompt path.

## 6. Auto-mode approver and human `Prompter`

1. **Turn refusal memory:** An identical call already denied or expired in the current turn is refused immediately without re-prompting.
2. **`permissions.ModeAuto` (`approver.Approver.Judge`):** If the request passes code-level eligibility checks (approver wired, not `permissions.PromptKindPathScope` or `permissions.PromptKindControlPlaneWrite`, not a background subagent, canonical args present, eligible policy, non-empty `permissions.ApproverContext.Task`, budget below ceiling), the gate calls `permissions.Approver.Judge` with a `permissions.ApproverRequest`. `approver.Approver.Judge` makes one non-streaming, tool-less model call (`models.WithoutPromptCache`, `models.WithoutBuiltins`, `models.AsSideCall`), bills it via `permissions.ApproverContext.Bill` / `permissions.ApproverServedBiller.BillWithServedModel`, and returns a `permissions.Verdict`:
   - `permissions.VerdictAllow`: permits once (never persisted).
   - `permissions.VerdictDeny`: records turn refusal and returns an error.
   - `permissions.VerdictEscalate` (or any model/parse/timeout error): falls through to the human `permissions.Prompter`, or refuses with `permissions.ErrEscalationRefused` when unattended escalation refusal is enabled.
3. **Human `permissions.Prompter`:** Fails with `permissions.ErrNoPrompter` if nil or `permissions.ErrPromptUndelivered` if live delivery is required with no subscribers. Waits with timeout (`permissions.ErrPromptExpired` on expiry), caps approver-escalated grants to `permissions.DecisionAllowOnce`, and applies the operator's `permissions.Decision` (`permissions.DecisionAllowOnce`, `permissions.DecisionAllowSession`, `permissions.DecisionAllowSessionVerb`, `permissions.DecisionAllowSessionTool`, `permissions.DecisionAllowAlways` persisted via `permissions.GrantStore.Persist`, or `permissions.DecisionDeny`).
