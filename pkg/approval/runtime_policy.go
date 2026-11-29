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

package approval

import (
	"google.golang.org/adk/v2/agent"

	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
)

// MutatingModeForConfig maps a config.Config's permission mode to the initial
// permissions.MutatingMode installed on its Gate (#1593).
func MutatingModeForConfig(cfg *config.Config) permissions.MutatingMode {
	if cfg == nil {
		return permissions.MutatingModeRequireApproval
	}
	if cfg.Permissions.Mode == config.PermissionModeYolo {
		return permissions.MutatingModeApply
	}
	return permissions.MutatingModeRequireApproval
}

// RuntimePolicyResolver returns a dynamic PolicyResolver that coordinates the
// durable write gate with permissions.Gate's runtime Mode, MutatingMode, and
// live interactive prompter (#1593):
//
//   - ModeYolo: OnMutationApply (policy/plan-first/denylist/capture still run;
//     no human park).
//   - ModePlan: OnMutationDryRun when MutatingModeDryRun is set, otherwise
//     OnMutationRequireApproval (CheckMutatingToolCallWithArgs denies in plan
//     mode without parking).
//   - ModeAllow: OnMutationDefer so Gate enforces explicit allowlists without
//     AuthorizeMutationCall bypassing them.
//   - ModeAuto: OnMutationDefer so Gate runs the model-backed Approver and its
//     escalation policy.
//   - ModeAcceptEdits: OnMutationDefer for file edits (write/edit/delete_file);
//     other mutations follow ModeAsk below.
//   - ModeAsk: honors explicit MutatingModeDryRun / MutatingModeApply; defers
//     when a live interactive prompter (TTY/TUI/active /perms/stream subscriber)
//     is attached (Decision 7) or when the call is already pre-allowed by
//     configured allowlists/session grants (unless a prior-state Capture rule
//     requires capture); otherwise returns OnMutationRequireApproval to park
//     durably via adk_request_confirmation.
func RuntimePolicyResolver(gate *permissions.Gate, policies []config.ToolPolicyConfig) PolicyResolver {
	var hasCapture func(string) bool
	if len(policies) > 0 {
		byName := indexToolPolicies(policies)
		hasCapture = func(toolName string) bool {
			p, _, ok := lookupToolPolicy(byName, toolName)
			return ok && p.Capture != nil
		}
	}
	return func(ctx agent.Context, toolName string, args map[string]any) OnMutation {
		if gate == nil {
			return OnMutationRequireApproval
		}
		g := gate.ResolveSessionGate(ctx)
		mutMode := g.MutatingMode()
		if mutMode == permissions.MutatingModeDryRun {
			return OnMutationDryRun
		}
		switch g.Mode() {
		case permissions.ModeYolo:
			return OnMutationApply
		case permissions.ModePlan:
			return OnMutationRequireApproval
		case permissions.ModeAllow:
			return OnMutationDefer
		case permissions.ModeAuto:
			return OnMutationDefer
		case permissions.ModeAcceptEdits:
			if isFileWriteTool(toolName) {
				return OnMutationDefer
			}
		}
		if mutMode == permissions.MutatingModeApply {
			return OnMutationApply
		}
		if g.HasLiveInteractivePrompter() {
			return OnMutationDefer
		}
		if (hasCapture == nil || !hasCapture(toolName)) && g.IsPreAllowedMutatingCall(ctx, toolName, args) {
			return OnMutationDefer
		}
		return OnMutationRequireApproval
	}
}

func isFileWriteTool(name string) bool {
	switch name {
	case "write_file", "edit_file", "delete_file":
		return true
	default:
		return false
	}
}
