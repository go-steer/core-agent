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

package config

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateSandbox_LandlockABI2To5Compat(t *testing.T) {
	orig := landlockABIFunc
	t.Cleanup(func() { landlockABIFunc = orig })

	for _, abi := range []int{2, 4, 5} {
		landlockABIFunc = func() (int, error) { return abi, nil }

		rejectCases := []struct {
			name string
			sb   SandboxConfig
		}{
			{
				name: "explicit bwrap",
				sb:   SandboxConfig{Mode: SandboxModeAuto, Driver: SandboxDriverBwrap, ScopeChildren: true},
			},
			{
				name: "explicit container",
				sb:   SandboxConfig{Mode: SandboxModeAuto, Driver: SandboxDriverContainer, ContainerImage: "alpine:3.20", ScopeChildren: true},
			},
			{
				name: "auto driver with container_image",
				sb:   SandboxConfig{Mode: SandboxModeAuto, Driver: SandboxDriverAuto, ContainerImage: "alpine:3.20", ScopeChildren: true},
			},
			{
				name: "enforce mode with auto driver",
				sb:   SandboxConfig{Mode: SandboxModeEnforce, Driver: SandboxDriverAuto, ScopeChildren: true},
			},
		}
		for _, tc := range rejectCases {
			cfg := DefaultConfig()
			sb := tc.sb
			cfg.Safety.Sandbox = &sb
			err := cfg.validateSandbox()
			if err == nil || !strings.Contains(err.Error(), "Landlock ABI") {
				t.Errorf("ABI %d %s: validateSandbox() = %v, want Landlock ABI incompatibility error", abi, tc.name, err)
			}
		}

		allowCases := []struct {
			name string
			sb   SandboxConfig
		}{
			{
				name: "auto mode with auto driver falls back at runtime",
				sb:   SandboxConfig{Mode: SandboxModeAuto, Driver: SandboxDriverAuto, ScopeChildren: true},
			},
			{
				name: "policy driver",
				sb:   SandboxConfig{Mode: SandboxModeAuto, Driver: SandboxDriverPolicy, ScopeChildren: true},
			},
			{
				name: "sandbox mode off",
				sb:   SandboxConfig{Mode: SandboxModeOff, Driver: SandboxDriverBwrap, ScopeChildren: true},
			},
			{
				name: "scope_children false",
				sb:   SandboxConfig{Mode: SandboxModeEnforce, Driver: SandboxDriverBwrap, ScopeChildren: false},
			},
		}
		for _, tc := range allowCases {
			cfg := DefaultConfig()
			sb := tc.sb
			cfg.Safety.Sandbox = &sb
			if err := cfg.validateSandbox(); err != nil {
				t.Errorf("ABI %d %s: validateSandbox() = %v, want nil", abi, tc.name, err)
			}
		}
	}

	// ABI 6+ allows combining scope_children with bwrap and container.
	landlockABIFunc = func() (int, error) { return 6, nil }
	for _, sb := range []SandboxConfig{
		{Mode: SandboxModeEnforce, Driver: SandboxDriverBwrap, ScopeChildren: true},
		{Mode: SandboxModeEnforce, Driver: SandboxDriverContainer, ContainerImage: "alpine:3.20", ScopeChildren: true},
	} {
		cfg := DefaultConfig()
		sbCopy := sb
		cfg.Safety.Sandbox = &sbCopy
		if err := cfg.validateSandbox(); err != nil {
			t.Errorf("ABI 6 %+v: validateSandbox() = %v, want nil", sb, err)
		}
	}

	// Unsupported Landlock does not trigger ABI 2–5 incompatibility error.
	landlockABIFunc = func() (int, error) { return 0, errors.New("unsupported") }
	cfg := DefaultConfig()
	cfg.Safety.Sandbox = &SandboxConfig{Mode: SandboxModeEnforce, Driver: SandboxDriverBwrap, ScopeChildren: true}
	if err := cfg.validateSandbox(); err != nil {
		t.Errorf("unsupported Landlock: validateSandbox() = %v, want nil", err)
	}
}
