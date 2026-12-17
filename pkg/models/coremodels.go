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

package models

import (
	"context"
	"iter"
	"maps"

	adkmodel "google.golang.org/adk/v2/model"

	"github.com/go-steer/core-models/adkv2"
	"github.com/go-steer/core-models/auth"
	"github.com/go-steer/core-models/llm"
	"github.com/go-steer/core-models/profile"
	coreusage "github.com/go-steer/core-models/usage"

	"github.com/go-steer/core-agent/v3/pkg/agentenv"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// Adapt turns a core-models model into the ADK v2 model.LLM core-agent
// runs, for every backend built on the library: the provider profiles,
// and the gemini, vertex, anthropic and anthropic-vertex facades
// (docs/archive/model-support-design.md).
//
// Beyond core-models' adkv2 shim it does three things core-agent needs:
//
//   - Copies the usage record's cache-write counts into the
//     CustomMetadata sidecar keys pkg/usage reads
//     (usage.CacheCreationTokensMetadataKey and the 1-hour share's
//     key), so cost accounting and usage.Rebuild over old event logs see
//     what the library reports. The genai usage fields the library
//     already fills (prompt, completion, cache reads, reasoning) pass
//     through untouched.
//   - Keeps the WithoutBuiltins unwrap: a library model that can drop
//     its server-side built-ins (Gemini's) comes back with a
//     WithoutBuiltins() model.LLM method, the duck type RunSubtask looks
//     for, so a subtask still drives the model with exactly its own
//     tools.
//   - Normalizes ADK v2.9.0's stamped req.Config.Labels["adk_agent_name"]
//     to GCP/Vertex AI label-value constraints ([a-z0-9_-], <= 63 bytes)
//     without mutating the caller's request, since core-agent allows
//     uppercase and 64-character subagent names.
func Adapt(m llm.LLM) adkmodel.LLM {
	a := adapted{inner: adkv2.Wrap(m)}
	if wb, ok := m.(interface{ WithoutBuiltins() llm.LLM }); ok {
		return adaptedWithBuiltins{adapted: a, lib: wb}
	}
	return a
}

type adapted struct {
	inner adkmodel.LLM
}

func (a adapted) Name() string { return a.inner.Name() }

func (a adapted) Capabilities() adkmodel.Capabilities { return a.inner.Capabilities() }

func (a adapted) GenerateContent(ctx context.Context, req *adkmodel.LLMRequest, stream bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	req = sanitizeAgentNameLabel(req)
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		for resp, err := range a.inner.GenerateContent(ctx, req, stream) {
			if resp != nil {
				BridgeUsage(resp)
			}
			if !yield(resp, err) {
				return
			}
		}
	}
}

const maxVertexLabelValueLen = 63

// sanitizeAgentNameLabel normalizes ADK v2.9.0's stamped
// req.Config.Labels["adk_agent_name"] value to GCP/Vertex AI label-value
// constraints (lowercase [a-z0-9_-], at most 63 bytes) without mutating
// the caller's request. core-agent accepts subagent names with uppercase
// letters and up to 64 characters; ADK stamps them verbatim. Already-valid
// values return req unchanged with zero allocations.
func sanitizeAgentNameLabel(req *adkmodel.LLMRequest) *adkmodel.LLMRequest {
	if req == nil || req.Config == nil || len(req.Config.Labels) == 0 {
		return req
	}
	raw, ok := req.Config.Labels[adkmodel.AgentNameLabel]
	if !ok {
		return req
	}
	clean := sanitizeGCPLabelValue(raw)
	if clean == raw {
		return req
	}
	reqCopy := *req
	cfgCopy := *req.Config
	labels := maps.Clone(req.Config.Labels)
	labels[adkmodel.AgentNameLabel] = clean
	cfgCopy.Labels = labels
	reqCopy.Config = &cfgCopy
	return &reqCopy
}

func isGCPLabelByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
}

func sanitizeGCPLabelValue(s string) string {
	valid := len(s) <= maxVertexLabelValueLen
	if valid {
		for i := range len(s) {
			if !isGCPLabelByte(s[i]) {
				valid = false
				break
			}
		}
	}
	if valid {
		return s
	}
	n := min(len(s), maxVertexLabelValueLen)
	buf := make([]byte, n)
	for i := range n {
		c := s[i]
		switch {
		case isGCPLabelByte(c):
			buf[i] = c
		case c >= 'A' && c <= 'Z':
			buf[i] = c + ('a' - 'A')
		default:
			buf[i] = '-'
		}
	}
	return string(buf)
}

type adaptedWithBuiltins struct {
	adapted
	lib interface{ WithoutBuiltins() llm.LLM }
}

// WithoutBuiltins returns the model without its server-side built-ins.
func (a adaptedWithBuiltins) WithoutBuiltins() adkmodel.LLM { return Adapt(a.lib.WithoutBuiltins()) }

// BridgeUsage copies the parts of core-models' usage record that
// genai's UsageMetadata cannot hold into the CustomMetadata sidecar
// pkg/usage reads: the cache-write bucket, and the 1-hour share of it
// that bills at 2x rather than 1.25x (#770). ToolUseTokens is
// deliberately not mapped: genai's field for it sits outside the prompt
// count, so guessing a mapping risks counting tokens twice.
//
// A count the library reports as zero writes nothing, matching what
// the pre-library Anthropic adapter wrote; pkg/usage reads an absent
// key as zero.
func BridgeUsage(resp *adkmodel.LLMResponse) {
	d, ok := coreusage.FromMetadata(resp.CustomMetadata)
	if !ok {
		return
	}
	if d.CacheWriteTokens != nil && *d.CacheWriteTokens > 0 {
		resp.CustomMetadata[usage.CacheCreationTokensMetadataKey] = *d.CacheWriteTokens
	}
	if d.CacheWrite1hTokens != nil && *d.CacheWrite1hTokens > 0 {
		resp.CustomMetadata[usage.CacheCreation1hTokensMetadataKey] = *d.CacheWrite1hTokens
	}
}

// ResolveProfileOptions decorates opts so a Google-ADC profile sends
// "Authorization: Bearer placeholder" when CORE_AGENT_GOOGLE_AUTH=injected
// (Agent Substrate's egress gateway replaces the header with a real
// token), instead of looking for Application Default Credentials in the
// sandbox.
func ResolveProfileOptions(opts profile.Options) profile.Options {
	if opts.Auth.DetectGoogle == nil && agentenv.InjectedGoogleAuthFrom(opts.Getenv) {
		opts.Auth.DetectGoogle = func(context.Context, []string) (auth.TokenSource, error) {
			return agentenv.InjectedGoogleStatic{}, nil
		}
	}
	return opts
}

// InjectedGoogleCredential returns a placeholder GoogleADC credential when
// CORE_AGENT_GOOGLE_AUTH=injected is set, or nil otherwise.
func InjectedGoogleCredential(ctx context.Context) (*auth.Credential, error) {
	if !agentenv.InjectedGoogleAuth() {
		return nil, nil
	}
	return auth.Config{Kind: auth.GoogleADC}.Resolve(ctx, auth.Options{
		DetectGoogle: func(context.Context, []string) (auth.TokenSource, error) {
			return agentenv.InjectedGoogleStatic{}, nil
		},
	})
}
