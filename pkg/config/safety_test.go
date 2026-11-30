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
	"encoding/json"
	"testing"
)

// Pin the safety.small_tier_parent validation accept set + the
// canonical constants. Default ("") accepts; explicit warn/refuse/
// allow accept; anything else is rejected. The CLI flag's accept set
// (cmd/core-agent/main.go) must stay in sync — if a fourth mode is
// added (e.g. "prompt"), both sides need bumping.
func TestValidate_SafetySmallTierParent(t *testing.T) {
	t.Parallel()
	cases := []struct {
		mode    string
		wantErr bool
	}{
		{"", false},
		{SmallTierParentWarn, false},
		{SmallTierParentRefuse, false},
		{SmallTierParentAllow, false},
		{"prompt", true}, // future mode — must error today
		{"WARN", true},   // case-sensitive guard against typos
		{"refuse ", true},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			c := DefaultConfig()
			c.Safety.SmallTierParent = tc.mode
			err := c.Validate()
			if tc.wantErr && err == nil {
				t.Errorf("Validate() with small_tier_parent=%q: got nil, want error", tc.mode)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("Validate() with small_tier_parent=%q: got %v, want nil", tc.mode, err)
			}
		})
	}
}

// Pin the safety.watchdog validation accept set (#660). Pre-fix this
// test fails to compile — there was no config field at all, so a
// recipe declaring its own runaway backstop was silently unenforceable
// and a typo'd value was silently ignored.
func TestValidate_SafetyWatchdog(t *testing.T) {
	t.Parallel()
	cases := []struct {
		mode    string
		wantErr bool
	}{
		{"", false},
		{WatchdogOff, false},
		{WatchdogWarn, false},
		{WatchdogFeedback, false},
		{WatchdogEnforce, false},
		{"enfroce", true}, // the typo an operator actually makes
		{"feedbck", true}, // ditto for the #159 rung
		{"prompt", true},  // designed-but-deferred mode — must error today
		{"feedback ", true},
		{"ENFORCE", true}, // case-sensitive guard, matching small_tier_parent
		{"enforce ", true},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			c := DefaultConfig()
			c.Safety.Watchdog = tc.mode
			err := c.Validate()
			if tc.wantErr && err == nil {
				t.Errorf("Validate() with watchdog=%q: got nil, want error", tc.mode)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("Validate() with watchdog=%q: got %v, want nil", tc.mode, err)
			}
		})
	}
}

// The field must actually round-trip from a config file — a struct tag
// typo would make `{"safety":{"watchdog":"enforce"}}` parse to the
// zero value and hand the recipe a silent warn-mode agent.
func TestSafetyWatchdog_UnmarshalsFromJSON(t *testing.T) {
	t.Parallel()
	var c Config
	if err := json.Unmarshal([]byte(`{"safety":{"watchdog":"enforce"}}`), &c); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if c.Safety.Watchdog != WatchdogEnforce {
		t.Errorf("safety.watchdog: got %q, want %q", c.Safety.Watchdog, WatchdogEnforce)
	}
}

// Pin the safety.bash_search_gate validation accept set (#158). Pre-fix
// this test fails to compile — there was no config field, so a recipe
// could not turn the gate down at all and had to disable bash wholesale.
func TestValidate_SafetyBashSearchGate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		mode    string
		wantErr bool
	}{
		{"", false},
		{BashSearchGateEnforce, false},
		{BashSearchGateWarn, false},
		{BashSearchGateAllow, false},
		{"off", true},   // the watchdog's vocabulary, not this one
		{"deny", true},  // plausible synonym for enforce — must error
		{"ALLOW", true}, // case-sensitive guard, matching watchdog
		{"allow ", true},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			c := DefaultConfig()
			c.Safety.BashSearchGate = tc.mode
			err := c.Validate()
			if tc.wantErr && err == nil {
				t.Errorf("Validate() with bash_search_gate=%q: got nil, want error", tc.mode)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("Validate() with bash_search_gate=%q: got %v, want nil", tc.mode, err)
			}
		})
	}
}

func TestSafetyBashSearchGate_UnmarshalsFromJSON(t *testing.T) {
	t.Parallel()
	var c Config
	if err := json.Unmarshal([]byte(`{"safety":{"bash_search_gate":"warn"}}`), &c); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if c.Safety.BashSearchGate != BashSearchGateWarn {
		t.Errorf("safety.bash_search_gate: got %q, want %q", c.Safety.BashSearchGate, BashSearchGateWarn)
	}
}

// Pin the safety.parallel_subagent_writes accept set (#653). The
// values are deliberately the same three words as small_tier_parent
// rather than a new vocabulary, so an operator who has met one guard
// can read the other.
func TestValidate_SafetyParallelSubagentWrites(t *testing.T) {
	t.Parallel()
	cases := []struct {
		mode    string
		wantErr bool
	}{
		{"", false},
		{ParallelSubagentWritesRefuse, false},
		{ParallelSubagentWritesWarn, false},
		{ParallelSubagentWritesAllow, false},
		{ParallelSubagentWritesWorktree, false},
		{"enforce", true}, // watchdog's vocabulary, not this one
		{"REFUSE", true},  // case-sensitive, matching every sibling
		{"allow ", true},
		{"true", true},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			c := DefaultConfig()
			c.Safety.ParallelSubagentWrites = tc.mode
			err := c.Validate()
			if tc.wantErr && err == nil {
				t.Errorf("Validate() with parallel_subagent_writes=%q: got nil, want error", tc.mode)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("Validate() with parallel_subagent_writes=%q: got %v, want nil", tc.mode, err)
			}
		})
	}
}

// Canonical-constant sanity. These strings are what operators type
// in their config and what the CLI flag accepts; a silent rename
// would break every existing config file in the wild.
func TestSmallTierParentConstants_AreStable(t *testing.T) {
	t.Parallel()
	// A slice, not a map: SmallTierParentWarn and WatchdogWarn are both
	// "warn", and duplicate constant keys don't compile.
	cases := []struct{ got, want string }{
		{SmallTierParentWarn, "warn"},
		{SmallTierParentRefuse, "refuse"},
		{SmallTierParentAllow, "allow"},
		{WatchdogOff, "off"},
		{WatchdogWarn, "warn"},
		{WatchdogFeedback, "feedback"},
		{WatchdogEnforce, "enforce"},
		{BashSearchGateEnforce, "enforce"},
		{BashSearchGateWarn, "warn"},
		{BashSearchGateAllow, "allow"},
		{ParallelSubagentWritesRefuse, "refuse"},
		{ParallelSubagentWritesWarn, "warn"},
		{ParallelSubagentWritesAllow, "allow"},
		{ParallelSubagentWritesWorktree, "worktree"},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("constant drift: got %q, want %q", tc.got, tc.want)
		}
	}
}

func TestValidate_SafetyProgressGuard(t *testing.T) {
	t.Parallel()
	fp := func(v float64) *float64 { return &v }
	ip := func(v int) *int { return &v }

	cases := []struct {
		name    string
		pg      *ProgressGuardConfig
		wantErr bool
	}{
		{"nil", nil, false},
		{"empty block", &ProgressGuardConfig{}, false},
		{"explicit zeros disable", &ProgressGuardConfig{WarnCostUSD: fp(0), MaxCostUSD: fp(0), MinTurns: ip(0)}, false},
		{"valid warn and max", &ProgressGuardConfig{WarnCostUSD: fp(0.50), MaxCostUSD: fp(1.50), MinTurns: ip(8)}, false},
		{"valid max only", &ProgressGuardConfig{MaxCostUSD: fp(0.40)}, false},
		{"negative warn", &ProgressGuardConfig{WarnCostUSD: fp(-0.01)}, true},
		{"negative max", &ProgressGuardConfig{MaxCostUSD: fp(-1.0)}, true},
		{"negative min_turns", &ProgressGuardConfig{MinTurns: ip(-1)}, true},
		{"warn equals max", &ProgressGuardConfig{WarnCostUSD: fp(1.0), MaxCostUSD: fp(1.0)}, true},
		{"warn exceeds max", &ProgressGuardConfig{WarnCostUSD: fp(2.0), MaxCostUSD: fp(1.0)}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := DefaultConfig()
			c.Safety.ProgressGuard = tc.pg
			err := c.Validate()
			if tc.wantErr && err == nil {
				t.Errorf("Validate(): got nil, want error")
			}
			if !tc.wantErr && err != nil {
				t.Errorf("Validate(): got %v, want nil", err)
			}
		})
	}
}

func TestSafetyProgressGuard_UnmarshalsFromJSON(t *testing.T) {
	t.Parallel()
	var c Config
	raw := `{"safety":{"watchdog":"enforce","progress_guard":{"warn_cost_usd":0.4,"max_cost_usd":1.2,"min_turns":6}}}`
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	pg := c.Safety.ProgressGuard
	if pg == nil || pg.WarnCostUSD == nil || pg.MaxCostUSD == nil || pg.MinTurns == nil {
		t.Fatalf("progress_guard did not unmarshal cleanly: %+v", pg)
	}
	if *pg.WarnCostUSD != 0.4 || *pg.MaxCostUSD != 1.2 || *pg.MinTurns != 6 {
		t.Errorf("progress_guard = (%v, %v, %d), want (0.4, 1.2, 6)", *pg.WarnCostUSD, *pg.MaxCostUSD, *pg.MinTurns)
	}
}
