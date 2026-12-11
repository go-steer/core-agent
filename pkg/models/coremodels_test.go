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
	"errors"
	"fmt"
	"iter"
	"strings"
	"testing"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/go-steer/core-models/llm"

	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// streamed yields what core-models' streaming dialects yield from
// v0.6.1 (llm.Response's contract): partial chunks, none marked
// TurnComplete, then the aggregate, the call's one TurnComplete. The
// last chunk carries usage too, as Gemini's does.
type streamed struct{}

func (streamed) Name() string { return "streamed" }

func (streamed) GenerateContent(_ context.Context, _ *llm.Request, _ bool) iter.Seq2[*llm.Response, error] {
	u := &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 100, CandidatesTokenCount: 10, TotalTokenCount: 110}
	content := genai.NewContentFromText("hi", genai.RoleModel)
	return func(yield func(*llm.Response, error) bool) {
		if !yield(&llm.Response{Content: content, Partial: true, UsageMetadata: u}, nil) {
			return
		}
		yield(&llm.Response{Content: content, TurnComplete: true, UsageMetadata: u}, nil)
	}
}

// TestAdapt_StreamedCallCountsOnce: usage.TurnTap commits on every
// TurnComplete event. core-models v0.6.0's Gemini dialect marked the
// last chunk as well as the aggregate, and a streamed call was billed
// twice; v0.6.1 marks only the aggregate. This pins that core-agent
// counts a call under that contract once.
func TestAdapt_StreamedCallCountsOnce(t *testing.T) {
	t.Parallel()
	m := Adapt(streamed{})
	var tap usage.TurnTap
	commits, input := 0, 0
	for resp, err := range m.GenerateContent(context.Background(), &adkmodel.LLMRequest{}, true) {
		if err != nil {
			t.Fatalf("GenerateContent: %v", err)
		}
		ev := &session.Event{LLMResponse: *resp}
		tap.Observe(ev)
		if u, ok := tap.Commit(ev); ok {
			commits++
			input += u.InputTokens
		}
	}
	if commits != 1 || input != 100 {
		t.Errorf("committed %d turns, %d input tokens; want 1 turn, 100 tokens", commits, input)
	}
}

type emptyResponseLLM struct{}

func (emptyResponseLLM) Name() string { return "empty-resp" }

func (emptyResponseLLM) GenerateContent(_ context.Context, _ *llm.Request, _ bool) iter.Seq2[*llm.Response, error] {
	return func(yield func(*llm.Response, error) bool) {
		yield(nil, fmt.Errorf("gemini: empty (%w)", llm.ErrEmptyResponse))
	}
}

// TestAdapt_EmptyResponseMatchesSentinel pins that models.Adapt (used
// by pkg/models/profiles as well as the direct facades) preserves
// errors.Is(err, models.ErrEmptyResponse) for core-models'
// llm.ErrEmptyResponse sentinel (#1234).
func TestAdapt_EmptyResponseMatchesSentinel(t *testing.T) {
	t.Parallel()
	m := Adapt(emptyResponseLLM{})
	var got error
	for _, err := range m.GenerateContent(context.Background(), &adkmodel.LLMRequest{}, false) {
		got = err
	}
	if !errors.Is(got, ErrEmptyResponse) {
		t.Fatalf("adapted error %v does not match models.ErrEmptyResponse", got)
	}
	if !errors.Is(got, llm.ErrEmptyResponse) {
		t.Fatalf("adapted error %v does not match core-models llm.ErrEmptyResponse", got)
	}
}

type capableLLM struct {
	streamed
	caps adkmodel.Capabilities
}

func (c capableLLM) Capabilities() adkmodel.Capabilities { return c.caps }

func (c capableLLM) WithoutBuiltins() llm.LLM { return c }

func TestAdapt_ForwardsCapabilities(t *testing.T) {
	t.Parallel()
	if got := Adapt(streamed{}).Capabilities(); got != (adkmodel.Capabilities{}) {
		t.Errorf("Adapt(streamed).Capabilities() = %+v, want zero", got)
	}
	want := adkmodel.Capabilities{AcceptsOutputSchemaAndTools: true}
	wrapped := Adapt(capableLLM{caps: want})
	if got := wrapped.Capabilities(); got != want {
		t.Errorf("Adapt(capable).Capabilities() = %+v, want %+v", got, want)
	}
	wb, ok := wrapped.(interface{ WithoutBuiltins() adkmodel.LLM })
	if !ok {
		t.Fatal("Adapt(capable) did not preserve WithoutBuiltins")
	}
	if got := wb.WithoutBuiltins().Capabilities(); got != want {
		t.Errorf("WithoutBuiltins().Capabilities() = %+v, want %+v", got, want)
	}
}

func TestSanitizeAgentNameLabel(t *testing.T) {
	t.Parallel()

	// Nil request, nil config, and empty label value are no-ops.
	if sanitizeAgentNameLabel(nil) != nil {
		t.Fatal("nil request should return nil")
	}
	emptyReq := &adkmodel.LLMRequest{
		Config: &genai.GenerateContentConfig{
			Labels: map[string]string{adkmodel.AgentNameLabel: ""},
		},
	}
	if got := sanitizeAgentNameLabel(emptyReq); got != emptyReq {
		t.Fatal("empty label triggered unnecessary copy")
	}

	// Already-valid lowercase value returns the exact original pointer (zero alloc).
	validReq := &adkmodel.LLMRequest{
		Config: &genai.GenerateContentConfig{
			Labels: map[string]string{adkmodel.AgentNameLabel: "core_agent-1"},
		},
	}
	if got := sanitizeAgentNameLabel(validReq); got != validReq {
		t.Fatalf("valid label triggered unnecessary copy")
	}

	// Non-ASCII UTF-8 bytes map to ASCII '-' without splitting runes.
	utf8Req := &adkmodel.LLMRequest{
		Config: &genai.GenerateContentConfig{
			Labels: map[string]string{adkmodel.AgentNameLabel: "Agent_é"},
		},
	}
	if got := sanitizeAgentNameLabel(utf8Req).Config.Labels[adkmodel.AgentNameLabel]; got != "agent_--" {
		t.Errorf("utf8 sanitized label = %q, want %q", got, "agent_--")
	}

	// Uppercase, invalid punctuation, and >63-byte values are normalized on a
	// shallow copy without mutating the caller's request or sibling labels.
	origLabels := map[string]string{
		adkmodel.AgentNameLabel: "SRE_Investigator.v2_" + strings.Repeat("Z", 50),
		"env":                   "Prod",
	}
	origReq := &adkmodel.LLMRequest{
		Config: &genai.GenerateContentConfig{Labels: origLabels},
	}
	got := sanitizeAgentNameLabel(origReq)
	if got == origReq || got.Config == origReq.Config {
		t.Fatal("sanitized request aliased caller request or config")
	}
	want := "sre_investigator-v2_" + strings.Repeat("z", 43)
	if len(want) != maxVertexLabelValueLen {
		t.Fatalf("test bug: len(want) = %d, want %d", len(want), maxVertexLabelValueLen)
	}
	if got.Config.Labels[adkmodel.AgentNameLabel] != want {
		t.Errorf("sanitized label = %q, want %q", got.Config.Labels[adkmodel.AgentNameLabel], want)
	}
	if got.Config.Labels["env"] != "Prod" {
		t.Errorf("unrelated label mutated: got %q, want %q", got.Config.Labels["env"], "Prod")
	}
	if origReq.Config.Labels[adkmodel.AgentNameLabel] != "SRE_Investigator.v2_"+strings.Repeat("Z", 50) {
		t.Errorf("caller's original Labels map was mutated: %v", origReq.Config.Labels)
	}
}
