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
	"testing"

	"github.com/go-steer/core-agent/v3/pkg/config"
)

// scope_children reaches the gate like the sandbox's other fields, reads
// the session's gate when the context carries one, and is off whenever the
// sandbox is off (mode "off", --no-sandbox).
func TestScopeBashChildrenFollowsTheGatesSandbox(t *testing.T) {
	ctx := context.Background()
	on := New(Options{Mode: ModeYolo, Sandbox: config.SandboxConfig{ScopeChildren: true}})
	if !on.ScopeBashChildren(ctx) {
		t.Error("a gate configured with scope_children doesn't scope bash children")
	}
	off := New(Options{Mode: ModeYolo, Sandbox: config.SandboxConfig{ScopeChildren: true, Mode: config.SandboxModeOff}})
	if off.ScopeBashChildren(ctx) {
		t.Error("sandbox mode off still scopes bash children")
	}
	unset := New(Options{Mode: ModeYolo})
	if unset.ScopeBashChildren(ctx) {
		t.Error("a gate without scope_children scopes bash children")
	}
	// A session's gate decides for its turns, either way.
	if !unset.ScopeBashChildren(WithSessionGate(ctx, on)) {
		t.Error("the session gate's scope_children was ignored")
	}
	if on.ScopeBashChildren(WithSessionGate(ctx, unset)) {
		t.Error("the template gate's scope_children overrode the session gate's")
	}
	// A gate derived for a session keeps its template's setting.
	if !on.DeriveForSession("s1", nil).ScopeBashChildren(ctx) {
		t.Error("a session gate derived from a scoping template doesn't scope bash children")
	}
	// SetSandbox replaces it, as it does the other fields.
	on.SetSandbox(config.SandboxConfig{})
	if on.ScopeBashChildren(ctx) {
		t.Error("SetSandbox without scope_children left it on")
	}
	var nilGate *Gate
	if nilGate.ScopeBashChildren(ctx) {
		t.Error("a nil gate scopes bash children")
	}
}
