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
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoad_MaxDailyCostUSD(t *testing.T) {
	t.Parallel()
	writeCfg := func(t *testing.T, body string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(body), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		return dir
	}

	t.Run("positive value accepted", func(t *testing.T) {
		t.Parallel()
		cfg, err := Load(writeCfg(t, `{"agent":{"max_daily_cost_usd":50.0}}`))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Agent.MaxDailyCostUSD == nil || *cfg.Agent.MaxDailyCostUSD != 50.0 {
			t.Fatalf("MaxDailyCostUSD = %v, want 50.0", cfg.Agent.MaxDailyCostUSD)
		}
	})

	t.Run("explicit zero accepted as disabled", func(t *testing.T) {
		t.Parallel()
		cfg, err := Load(writeCfg(t, `{"agent":{"max_daily_cost_usd":0}}`))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Agent.MaxDailyCostUSD == nil || *cfg.Agent.MaxDailyCostUSD != 0 {
			t.Fatalf("MaxDailyCostUSD = %v, want pointer to 0", cfg.Agent.MaxDailyCostUSD)
		}
	})

	t.Run("omitted stays nil", func(t *testing.T) {
		t.Parallel()
		cfg, err := Load(writeCfg(t, `{}`))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Agent.MaxDailyCostUSD != nil {
			t.Fatalf("MaxDailyCostUSD = %v, want nil", *cfg.Agent.MaxDailyCostUSD)
		}
	})

	t.Run("negative rejected", func(t *testing.T) {
		t.Parallel()
		_, err := Load(writeCfg(t, `{"agent":{"max_daily_cost_usd":-10}}`))
		if err == nil || !strings.Contains(err.Error(), "agent.max_daily_cost_usd") {
			t.Fatalf("Load(-10) err = %v, want error mentioning agent.max_daily_cost_usd", err)
		}
	})

	t.Run("NaN and Inf rejected by Validate", func(t *testing.T) {
		t.Parallel()
		for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
			cfg := DefaultConfig()
			val := v
			cfg.Agent.MaxDailyCostUSD = &val
			if err := cfg.Validate(); err == nil {
				t.Errorf("Validate(%v) = nil, want error", v)
			}
		}
	})

	t.Run("close typo fails Load fatally", func(t *testing.T) {
		t.Parallel()
		_, err := Load(writeCfg(t, `{"agent":{"max_daily_cot_us":50}}`))
		if err == nil {
			t.Fatalf("Load(typo max_daily_cot_us) = nil, want fatal unknown-key error")
		}
	})
}
