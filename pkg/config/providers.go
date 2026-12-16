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
	"bytes"
	"fmt"
	"slices"
	"strings"

	"github.com/go-steer/core-models/profile"
)

// Provider profiles (docs/archive/model-support-design.md, core-models phase
// L3'): every model.provider beyond core-agent's own six names.
//
// A profile comes from one of two places. core-models ships built-ins
// (vertex-maas, openai, xai, sap-ai-core, vllm, sglang, ollama,
// openai-compatible), selectable as they are or extended; an operator
// declares the rest under `providers` in .agents/config.json, in
// core-models' schema. The six names below stay core-agent's: a profile
// cannot take one, so `--provider anthropic` means the same thing
// whatever a config declares.

// coreProviders are the provider names core-agent resolves itself, in
// the order error messages list them.
var coreProviders = []string{ProviderGemini, ProviderVertex, ProviderAnthropic, ProviderAnthropicVertex, ProviderEcho, ProviderScripted}

// IsCoreProvider reports whether name is one of core-agent's own
// providers rather than a profile.
func IsCoreProvider(name string) bool { return slices.Contains(coreProviders, name) }

// KnownProvider reports whether name selects a provider: empty
// (auto-detect), one of core-agent's own, a core-models built-in
// profile, or a profile this config declares.
func (c *Config) KnownProvider(name string) bool {
	if name == "" || IsCoreProvider(name) {
		return true
	}
	_, ok := c.Profile(name)
	return ok
}

// IsProfileProvider reports whether name selects a provider profile.
func (c *Config) IsProfileProvider(name string) bool {
	return name != "" && !IsCoreProvider(name) && c.KnownProvider(name)
}

// Profile returns the profile name selects, declared ones first, with
// any `extends` left unexpanded (core-models expands at open).
func (c *Config) Profile(name string) (profile.Profile, bool) {
	if IsCoreProvider(name) {
		return profile.Profile{}, false
	}
	p, err := profile.Find(name, c.Providers)
	if err != nil {
		return profile.Profile{}, false
	}
	return p, true
}

// ProfileNames lists every selectable profile: core-models' built-ins,
// then the declared ones, sorted and without duplicates.
func (c *Config) ProfileNames() []string {
	names := profile.BuiltinNames()
	for _, p := range c.Providers {
		names = append(names, p.Name)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

func (c *Config) providerChoices() string {
	return strings.Join(coreProviders, ", ") + ", or a provider profile (" + strings.Join(c.ProfileNames(), ", ") + ")"
}

// validateProviders checks the declared profiles' shape. Shape only: a
// profile is checked against the environment (variables set,
// credentials found) when it is opened, so a profile nobody selects
// never fails a run for want of its API key.
func (c *Config) validateProviders() error {
	seen := map[string]bool{}
	type backendMode struct {
		profile  string
		isolated bool
	}
	modes := map[string]backendMode{}
	for i, p := range c.Providers {
		if p.Name == "" {
			return fmt.Errorf("config: providers[%d] has no name", i)
		}
		if IsCoreProvider(p.Name) {
			return fmt.Errorf("config: providers[%d]: %q is one of core-agent's own providers; give the profile another name", i, p.Name)
		}
		if seen[p.Name] {
			return fmt.Errorf("config: providers[%d]: profile %q is declared twice", i, p.Name)
		}
		seen[p.Name] = true
		expanded, err := profile.Expand(p)
		if err == nil {
			err = expanded.Validate()
		}
		if err != nil {
			return fmt.Errorf("config: providers[%d] (%s): %w", i, p.Name, err)
		}
		backend := strings.ToLower(expanded.BackendName())
		isolated := expanded.IsolatedPricing()
		if prev, ok := modes[backend]; ok && prev.isolated != isolated {
			return fmt.Errorf("config: profiles %q and %q share backend %q but disagree on pricing (isolated or shared); give one its own backend",
				prev.profile, expanded.Name, backend)
		}
		modes[backend] = backendMode{profile: expanded.Name, isolated: isolated}
	}
	return nil
}

// ProfileContextWindows collects the input window each profile model
// states (profile.Profile.ContextWindowFor), keyed by model id, for
// pkg/usage's compaction sizing. It is the window as that server serves
// it, which for a self-hosted model is often below the model's published
// one (a vLLM --max-model-len). Nil when no routed profile declares one.
//
// Only profiles this process routes to count: model.provider first,
// then each subagents[].model.provider in declaration order, and the
// first to state a window for an id wins. A profile that is merely
// declared contributes nothing. The map is keyed by bare model id and
// pkg/usage consults it ahead of the catalog for every provider, so a
// window from a profile nothing uses — a proxy declaring
// gemini-2.5-flash at 32K — would otherwise resize native sessions of
// that model, and a second declaration of the serving model could
// outrank the server actually serving it.
//
// Profiles are read with extends applied, and a selected built-in is
// read even though nobody declared it. No v0.8.0 built-in states a
// window; that is so a later one counts without a change here.
func (c *Config) ProfileContextWindows() map[string]int {
	var profiles []profile.Profile
	seen := map[string]bool{}
	route := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		p, ok := c.Profile(name)
		if !ok {
			return
		}
		if x, err := profile.Expand(p); err == nil {
			p = x
		}
		profiles = append(profiles, p)
	}
	route(c.Model.Provider)
	for _, s := range c.Subagents {
		if s.Model != nil {
			route(s.Model.Provider)
		}
	}
	var out map[string]int
	for _, p := range profiles {
		for _, m := range p.Models {
			n, ok := p.ContextWindowFor(m.ID)
			if !ok {
				continue
			}
			if _, dup := out[m.ID]; dup {
				continue
			}
			if out == nil {
				out = map[string]int{}
			}
			out[m.ID] = n
		}
	}
	return out
}

// ProfileRates collects the per-model rates the declared profiles
// carry, keyed by model id, for pkg/pricing's lowest-precedence layer:
// the operator's price for a model no published catalog covers, such
// as a self-hosted one. The first profile to declare a model wins.
// Profiles with isolated pricing (such as sap-ai-core) are excluded from
// the bare-key map so their backend-specific rates are only consulted
// under "<backend>/<model>".
func (c *Config) ProfileRates() PricingMap {
	var out PricingMap
	for _, p := range c.Providers {
		expanded := p
		if x, err := profile.Expand(p); err == nil {
			expanded = x
		}
		if expanded.IsolatedPricing() {
			continue
		}
		for _, m := range expanded.Models {
			if m.Rates == nil {
				continue
			}
			if out == nil {
				out = PricingMap{}
			}
			if _, dup := out[m.ID]; dup {
				continue
			}
			out[m.ID] = PricingConfig{
				InputPerMTok:              m.Rates.InputPerMTok,
				CachedInputPerMTok:        m.Rates.CachedInputPerMTok,
				CacheCreationInputPerMTok: m.Rates.CacheWritePerMTok,
				OutputPerMTok:             m.Rates.OutputPerMTok,
			}
		}
	}
	return out
}

// strictProviders re-decodes every top-level `providers` block of a
// config file (matching case-insensitively like encoding/json, and
// inspecting duplicate blocks rather than only the last) with
// core-models' strict decoder, which refuses unknown keys (#1442).
func strictProviders(data []byte) error {
	pairs, err := parseOrderedObject(data)
	if err != nil {
		return nil // a parse error is the caller's to report; no block is fine
	}
	for _, p := range pairs {
		if !strings.EqualFold(p.key, "providers") {
			continue
		}
		trimmed := bytes.TrimSpace(p.val)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		if _, err := profile.DecodeJSON(trimmed); err != nil {
			return err
		}
	}
	return nil
}
