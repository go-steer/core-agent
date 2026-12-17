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

package agent

import (
	"strings"
	"testing"

	"google.golang.org/genai"
)

func textContent(role, text string) *genai.Content {
	return &genai.Content{Role: role, Parts: []*genai.Part{{Text: text}}}
}

func callContent(ids ...string) *genai.Content {
	c := &genai.Content{Role: genai.RoleModel}
	for _, id := range ids {
		c.Parts = append(c.Parts, &genai.Part{FunctionCall: &genai.FunctionCall{ID: id, Name: "tool_" + id}})
	}
	return c
}

func respContent(ids ...string) *genai.Content {
	c := &genai.Content{Role: genai.RoleUser}
	for _, id := range ids {
		c.Parts = append(c.Parts, &genai.Part{FunctionResponse: &genai.FunctionResponse{ID: id, Name: "tool_" + id, Response: map[string]any{"ok": true}}})
	}
	return c
}

// shape renders the normalized slice compactly for assertions:
// t=<text>, c=<callID>, r=<respID>, parts within a content joined by
// "+", contents by " ".
func shape(contents []*genai.Content) string {
	s := ""
	for i, c := range contents {
		if i > 0 {
			s += " "
		}
		for j, p := range c.Parts {
			if j > 0 {
				s += "+"
			}
			switch {
			case p == nil:
				// Renders rather than panics: emitting a nil part is a
				// regression this helper should report, not crash on.
				s += "<nil>"
			case p.FunctionCall != nil:
				s += "c=" + p.FunctionCall.ID
			case p.FunctionResponse != nil:
				s += "r=" + p.FunctionResponse.ID
			default:
				s += "t=" + p.Text
			}
		}
	}
	return s
}

func TestNormalizeToolPairs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   []*genai.Content
		want string
	}{
		{
			name: "paired adjacent history unchanged",
			in: []*genai.Content{
				textContent(genai.RoleUser, "q"),
				callContent("1"),
				respContent("1"),
				textContent(genai.RoleModel, "a"),
			},
			want: "t=q c=1 r=1 t=a",
		},
		{
			name: "dangling call stripped, surrounding text survives",
			in: []*genai.Content{
				textContent(genai.RoleUser, "q"),
				{Role: genai.RoleModel, Parts: []*genai.Part{
					{Text: "let me check"},
					{FunctionCall: &genai.FunctionCall{ID: "dead", Name: "tool_dead"}},
				}},
			},
			want: "t=q t=let me check",
		},
		{
			name: "call-only content with no response dropped entirely",
			in: []*genai.Content{
				textContent(genai.RoleUser, "q"),
				callContent("dead"),
			},
			want: "t=q",
		},
		{
			name: "orphaned response dropped",
			in: []*genai.Content{
				respContent("ghost"),
				textContent(genai.RoleUser, "q"),
			},
			want: "t=q",
		},
		{
			name: "distant repair response relocated behind its call",
			in: []*genai.Content{
				callContent("1"),
				textContent(genai.RoleModel, "note in between"),
				textContent(genai.RoleUser, "another message"),
				respContent("1"), // e.g. #537 tail-repair event
			},
			want: "c=1 r=1 t=note in between t=another message",
		},
		{
			name: "parallel calls one answered one not",
			in: []*genai.Content{
				callContent("a", "b"),
				respContent("a"),
			},
			want: "c=a r=a",
		},
		{
			name: "two call events each pull their own response",
			in: []*genai.Content{
				callContent("1"),
				respContent("1"),
				callContent("2"),
				respContent("2"),
			},
			want: "c=1 r=1 c=2 r=2",
		},
		{
			name: "empty input",
			in:   nil,
			want: "",
		},
		{
			// Review F1: empty-ID pairs (replayed Gemini-origin
			// histories, #367) must pair positionally by name+order —
			// a valid two-pair history must come out unchanged, not
			// collapse both responses behind the first call.
			name: "empty-ID pairs pair positionally",
			in: []*genai.Content{
				callContent(""),
				respContent(""),
				textContent(genai.RoleUser, "mid"),
				callContent(""),
				respContent(""),
			},
			want: "c= r= t=mid c= r=",
		},
		{
			// Review F2: an orphaned response sharing a content with
			// text loses only the response part, not the text.
			name: "orphaned response part dropped, sibling text survives",
			in: []*genai.Content{
				textContent(genai.RoleUser, "q"),
				{Role: genai.RoleUser, Parts: []*genai.Part{
					{FunctionResponse: &genai.FunctionResponse{ID: "ghost", Name: "tool_ghost"}},
					{Text: "user typed this too"},
				}},
			},
			want: "t=q t=user typed this too",
		},
		{
			// Review F3: a degenerate content mixing a response with a
			// further call keeps the whole chain answered and adjacent.
			name: "mixed response+call content chains correctly",
			in: []*genai.Content{
				callContent("x"),
				{Role: genai.RoleUser, Parts: []*genai.Part{
					{FunctionResponse: &genai.FunctionResponse{ID: "x", Name: "tool_x"}},
					{FunctionCall: &genai.FunctionCall{ID: "y", Name: "tool_y"}},
				}},
				respContent("y"),
			},
			want: "c=x r=x+c=y r=y",
		},
		{
			// F1: an annotation-only part carries no `data` oneof
			// member, so Vertex 400s the whole request over it. Its
			// text sibling has to survive the drop.
			name: "thought-only part dropped, sibling text survives",
			in: []*genai.Content{
				{Role: genai.RoleModel, Parts: []*genai.Part{
					{Text: "a"},
					{Thought: true, ThoughtSignature: []byte("sig")},
				}},
			},
			want: "t=a",
		},
		{
			name: "content of nothing but an empty part is dropped",
			in: []*genai.Content{
				textContent(genai.RoleUser, "q"),
				{Role: genai.RoleModel, Parts: []*genai.Part{{}}},
				textContent(genai.RoleModel, "a"),
			},
			want: "t=q t=a",
		},
		{
			name: "nil part dropped",
			in: []*genai.Content{
				{Role: genai.RoleModel, Parts: []*genai.Part{nil, {Text: "a"}}},
			},
			want: "t=a",
		},
		{
			// The drop must not disturb pairing: the call still finds
			// its response and stays adjacent to it.
			name: "empty part between a call and its response",
			in: []*genai.Content{
				{Role: genai.RoleModel, Parts: []*genai.Part{
					{FunctionCall: &genai.FunctionCall{ID: "1", Name: "tool_1"}},
					{},
				}},
				respContent("1"),
			},
			want: "c=1 r=1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := shape(normalizeToolPairs(tc.in)); got != tc.want {
				t.Errorf("normalizeToolPairs = %q, want %q", got, tc.want)
			}
		})
	}
}

// F1 regression, stated as the invariant rather than as a shape: no
// part normalization emits may be one the API will reject.
//
// A single data-less part anywhere in a session's history is not a
// dropped part — it is a 400 for the entire request:
//
//	contents[N].parts[M].data: required oneof field 'data' must have
//	one initialized field
//
// which killed every /btw call and every compaction for the rest of
// that session's life during the #799 GKE smoke run. Enumerating
// shapes is not enough here; the property is what matters, because the
// producer of the bad part was never identified and the next one may
// look different.
func TestNormalizeToolPairs_EmitsNoDataLessPart(t *testing.T) {
	t.Parallel()
	in := []*genai.Content{
		textContent(genai.RoleUser, "q"),
		{Role: genai.RoleModel, Parts: []*genai.Part{{}}},
		{Role: genai.RoleModel, Parts: []*genai.Part{nil}},
		{Role: genai.RoleModel, Parts: []*genai.Part{
			{Thought: true, ThoughtSignature: []byte("sig")},
			{Text: "thinking out loud"},
		}},
		{Role: genai.RoleModel, Parts: []*genai.Part{
			{VideoMetadata: &genai.VideoMetadata{}},
			{FunctionCall: &genai.FunctionCall{ID: "1", Name: "tool_1"}},
		}},
		respContent("1"),
		{Role: genai.RoleModel, Parts: []*genai.Part{
			{FunctionCall: &genai.FunctionCall{ID: "dead", Name: "tool_dead"}},
		}},
	}
	got := normalizeToolPairs(in)
	if len(got) == 0 {
		t.Fatal("normalizeToolPairs dropped everything; the good parts must survive")
	}
	for i, c := range got {
		if len(c.Parts) == 0 {
			t.Errorf("content %d emitted with zero parts", i)
		}
		for j, p := range c.Parts {
			if !partCarriesData(p) {
				t.Errorf("content %d part %d carries no data oneof member: %#v", i, j, p)
			}
		}
	}
	// And the surviving content is still the real conversation.
	if want := "t=q t=thinking out loud c=1 r=1"; shape(got) != want {
		t.Errorf("shape = %q, want %q", shape(got), want)
	}
}

// The originals alias live event contents — normalization must never
// mutate them, even when it filters parts.
func TestNormalizeToolPairs_DoesNotMutateInput(t *testing.T) {
	t.Parallel()
	mixed := &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
		{Text: "keep"},
		{FunctionCall: &genai.FunctionCall{ID: "dead", Name: "tool_dead"}},
	}}
	in := []*genai.Content{mixed}
	_ = normalizeToolPairs(in)
	if len(mixed.Parts) != 2 {
		t.Errorf("input content mutated: %d parts, want 2", len(mixed.Parts))
	}
}

func TestFlattenTrailingToolLoop(t *testing.T) {
	t.Parallel()

	t.Run("empty input", func(t *testing.T) {
		t.Parallel()
		if got := flattenTrailingToolLoop(nil); got != nil {
			t.Errorf("got %v, want nil", got)
		}
	})

	t.Run("closed tool loop unchanged and pointer identical", func(t *testing.T) {
		t.Parallel()
		in := []*genai.Content{
			textContent(genai.RoleUser, "q"),
			callContent("1"),
			respContent("1"),
			textContent(genai.RoleModel, "done"),
		}
		got := flattenTrailingToolLoop(in)
		if shape(got) != "t=q c=1 r=1 t=done" {
			t.Fatalf("shape = %q, want closed history untouched", shape(got))
		}
		for i := range in {
			if got[i] != in[i] {
				t.Errorf("content %d was copied unnecessarily", i)
			}
		}
	})

	t.Run("single-step open tool loop flattened and input not mutated", func(t *testing.T) {
		t.Parallel()
		call := &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
			{Text: "checking"},
			{FunctionCall: &genai.FunctionCall{ID: "c1", Name: "read_file", Args: map[string]any{"path": "a.go"}}},
		}}
		resp := &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{
			{FunctionResponse: &genai.FunctionResponse{ID: "c1", Name: "read_file", Response: map[string]any{"content": "package a"}}},
			{Text: "extra user note"},
		}}
		in := []*genai.Content{textContent(genai.RoleUser, "q"), call, resp}
		got := flattenTrailingToolLoop(in)

		if len(got) != 3 {
			t.Fatalf("len = %d, want 3", len(got))
		}
		if got[1].Role != genai.RoleModel || got[2].Role != genai.RoleUser {
			t.Fatalf("roles = [%s, %s, %s], want [user, model, user]", got[0].Role, got[1].Role, got[2].Role)
		}
		for i, c := range got {
			if hasToolPart(c) {
				t.Errorf("content %d still has a tool part: %#v", i, c.Parts)
			}
			for j, p := range c.Parts {
				if !partCarriesData(p) {
					t.Errorf("content %d part %d carries no data: %#v", i, j, p)
				}
			}
		}
		modelText := got[1].Parts[0].Text + "\n" + got[1].Parts[1].Text
		if !strings.Contains(modelText, "checking") || !strings.Contains(modelText, `read_file({"path":"a.go"})`) {
			t.Errorf("flattened model text = %q, want sibling text and formatted call", modelText)
		}
		userText := got[2].Parts[0].Text + "\n" + got[2].Parts[1].Text
		if !strings.Contains(userText, `read_file`) || !strings.Contains(userText, `"package a"`) || !strings.Contains(userText, "extra user note") {
			t.Errorf("flattened user text = %q, want formatted response and sibling text", userText)
		}
		// Original live event contents must remain untouched.
		if call.Parts[1].FunctionCall == nil || resp.Parts[0].FunctionResponse == nil {
			t.Error("input contents were mutated")
		}
	})

	t.Run("multi-step open tool loop flattens entire trailing chain", func(t *testing.T) {
		t.Parallel()
		in := []*genai.Content{
			textContent(genai.RoleUser, "investigate"),
			callContent("1"),
			respContent("1"),
			callContent("2"),
			respContent("2"),
		}
		got := flattenTrailingToolLoop(in)
		if len(got) != 5 {
			t.Fatalf("len = %d, want 5", len(got))
		}
		for i, c := range got {
			if hasToolPart(c) {
				t.Errorf("content %d still has a tool part after flattening multi-step loop: %#v", i, c.Parts)
			}
		}
		if !strings.Contains(got[1].Parts[0].Text, "tool_1") || !strings.Contains(got[3].Parts[0].Text, "tool_2") {
			t.Errorf("flattened calls lost tool names: %q, %q", got[1].Parts[0].Text, got[3].Parts[0].Text)
		}
	})

	t.Run("closed turn followed by open tool loop preserves earlier closed turn", func(t *testing.T) {
		t.Parallel()
		in := []*genai.Content{
			textContent(genai.RoleUser, "turn 1"),
			callContent("1"),
			respContent("1"),
			textContent(genai.RoleModel, "turn 1 answer"),
			textContent(genai.RoleUser, "turn 2"),
			callContent("2"),
			respContent("2"),
		}
		got := flattenTrailingToolLoop(in)
		if len(got) != 7 {
			t.Fatalf("len = %d, want 7", len(got))
		}
		// Turn 1's closed tool exchange stays untouched.
		if got[1] != in[1] || got[2] != in[2] || !hasToolPart(got[1]) || !hasToolPart(got[2]) {
			t.Errorf("earlier closed tool exchange was unexpectedly altered: %q", shape(got[:4]))
		}
		// Turn 2's trailing open tool exchange is flattened.
		if hasToolPart(got[5]) || hasToolPart(got[6]) {
			t.Errorf("trailing open tool exchange still has tool parts: %q", shape(got[5:]))
		}
	})

	t.Run("parallel responses and trailing user message coalesce cleanly", func(t *testing.T) {
		t.Parallel()
		in := []*genai.Content{
			textContent(genai.RoleUser, "q"),
			callContent("a", "b"),
			respContent("a"),
			respContent("b"),
			textContent(genai.RoleUser, "follow up"),
		}
		got := flattenTrailingToolLoop(in)
		if len(got) != 3 {
			t.Fatalf("len = %d, want 3 (user, model, coalesced user); got roles %v", len(got), contentRoles(got))
		}
		if got[0].Role != genai.RoleUser || got[1].Role != genai.RoleModel || got[2].Role != genai.RoleUser {
			t.Fatalf("roles = %v, want [user model user]", contentRoles(got))
		}
		if len(got[2].Parts) != 3 {
			t.Fatalf("coalesced user has %d parts, want 3 (resp a, resp b, follow up)", len(got[2].Parts))
		}
		if !strings.Contains(got[2].Parts[0].Text, "tool_a") ||
			!strings.Contains(got[2].Parts[1].Text, "tool_b") ||
			got[2].Parts[2].Text != "follow up" {
			t.Errorf("coalesced user parts = %#v", got[2].Parts)
		}
	})

	t.Run("role-less audit rows do not mask or split an open tool loop", func(t *testing.T) {
		t.Parallel()
		in := []*genai.Content{
			textContent(genai.RoleUser, "q"),
			callContent("1"),
			respContent("1"),
			{Role: "", Parts: []*genai.Part{{Text: "audit-mid"}}},
			callContent("2"),
			respContent("2"),
			{Role: "", Parts: []*genai.Part{{Text: "audit-tail"}}},
		}
		got := flattenTrailingToolLoop(in)
		for i, c := range got {
			if hasToolPart(c) {
				t.Errorf("content %d still has a tool part despite audit rows: %#v", i, c.Parts)
			}
		}
	})

	t.Run("degenerate thought+tool part becomes plain non-thought text", func(t *testing.T) {
		t.Parallel()
		in := []*genai.Content{
			{Role: genai.RoleModel, Parts: []*genai.Part{{Thought: true, ThoughtSignature: []byte("sig"), FunctionCall: &genai.FunctionCall{ID: "c1", Name: "ping"}}}},
			respContent("c1"),
		}
		got := flattenTrailingToolLoop(in)
		if len(got) != 2 || got[0].Parts[0].Thought || len(got[0].Parts[0].ThoughtSignature) != 0 || hasToolPart(got[0]) {
			t.Errorf("got[0] = %#v, want plain non-thought text part", got[0])
		}
	})
}

func TestAppendUserText(t *testing.T) {
	t.Parallel()

	t.Run("empty history", func(t *testing.T) {
		t.Parallel()
		got := appendUserText(nil, "hello")
		if len(got) != 1 || got[0].Role != genai.RoleUser || got[0].Parts[0].Text != "hello" {
			t.Fatalf("got = %#v", got)
		}
	})

	t.Run("after model appends new user content", func(t *testing.T) {
		t.Parallel()
		in := []*genai.Content{textContent(genai.RoleUser, "q"), textContent(genai.RoleModel, "a")}
		got := appendUserText(in, "btw")
		if len(got) != 3 || got[2].Role != genai.RoleUser || got[2].Parts[0].Text != "btw" {
			t.Fatalf("got = %#v", got)
		}
	})

	t.Run("after plain user merges without mutating input", func(t *testing.T) {
		t.Parallel()
		orig := textContent(genai.RoleUser, "prior")
		in := []*genai.Content{orig}
		got := appendUserText(in, "btw")
		if len(got) != 1 || len(got[0].Parts) != 2 || got[0].Parts[0].Text != "prior" || got[0].Parts[1].Text != "btw" {
			t.Fatalf("got = %#v", got)
		}
		if len(orig.Parts) != 1 {
			t.Errorf("input content mutated: len(Parts) = %d, want 1", len(orig.Parts))
		}
	})

	t.Run("trailing audit row does not prevent merging onto prior user", func(t *testing.T) {
		t.Parallel()
		orig := textContent(genai.RoleUser, "prior")
		in := []*genai.Content{orig, {Role: "", Parts: []*genai.Part{{Text: "audit-tail"}}}}
		got := appendUserText(in, "btw")
		if len(got) != 1 || got[0].Role != genai.RoleUser || len(got[0].Parts) != 2 || got[0].Parts[0].Text != "prior" || got[0].Parts[1].Text != "btw" {
			t.Fatalf("got = %#v, want single merged user content", got)
		}
		if len(orig.Parts) != 1 {
			t.Errorf("input content mutated: len(Parts) = %d, want 1", len(orig.Parts))
		}
	})

	t.Run("audit-only history yields single user content", func(t *testing.T) {
		t.Parallel()
		in := []*genai.Content{{Role: "", Parts: []*genai.Part{{Text: "audit-only"}}}}
		got := appendUserText(in, "btw")
		if len(got) != 1 || got[0].Role != genai.RoleUser || got[0].Parts[0].Text != "btw" {
			t.Fatalf("got = %#v, want single user content", got)
		}
	})
}

func TestFlattenTrailingToolLoop_CoalescingAndAuditRows(t *testing.T) {
	t.Parallel()

	t.Run("audit row between parallel responses does not break coalescing or btw merge", func(t *testing.T) {
		t.Parallel()
		in := []*genai.Content{
			textContent(genai.RoleUser, "q"),
			callContent("a", "b"),
			respContent("a"),
			{Role: "", Parts: []*genai.Part{{Text: "audit-mid"}}},
			respContent("b"),
			{Role: "", Parts: []*genai.Part{{Text: "audit-tail"}}},
		}
		flat := flattenTrailingToolLoop(in)
		if got := contentRoles(flat); len(got) != 3 || got[0] != genai.RoleUser || got[1] != genai.RoleModel || got[2] != genai.RoleUser {
			t.Fatalf("flattened roles = %v, want [user model user]", got)
		}
		if len(flat[2].Parts) != 2 {
			t.Fatalf("coalesced user parts = %d, want 2", len(flat[2].Parts))
		}
		withBtw := appendUserText(flat, "side q")
		if got := contentRoles(withBtw); len(got) != 3 || got[2] != genai.RoleUser || len(withBtw[2].Parts) != 3 {
			t.Fatalf("after appendUserText: roles=%v parts=%d, want [user model user] with 3 parts", got, len(withBtw[2].Parts))
		}
	})

	t.Run("coalesces across start boundary when preceding content has same role without mutating input", func(t *testing.T) {
		t.Parallel()
		// Reaches here when a prior compaction summary (RoleModel) or a
		// model text turn stripped of a dangling call precedes an open
		// tool loop, optionally separated by a role-less audit row.
		priorModel := textContent(genai.RoleModel, "prior summary")
		in := []*genai.Content{
			priorModel,
			{Role: "", Parts: []*genai.Part{{Text: "audit-before-start"}}},
			callContent("1"),
			respContent("1"),
		}
		got := flattenTrailingToolLoop(in)
		if roles := contentRoles(got); len(roles) != 2 || roles[0] != genai.RoleModel || roles[1] != genai.RoleUser {
			t.Fatalf("roles = %v, want [model user]", roles)
		}
		if len(got[0].Parts) != 2 || got[0].Parts[0].Text != "prior summary" || !strings.Contains(got[0].Parts[1].Text, "tool_1") {
			t.Errorf("merged model parts = %#v, want prior summary + flattened tool_1 call", got[0].Parts)
		}
		if len(priorModel.Parts) != 1 {
			t.Errorf("input priorModel was mutated: len(Parts) = %d, want 1", len(priorModel.Parts))
		}
	})

	t.Run("preserves literal angle brackets and ampersands without HTML escaping", func(t *testing.T) {
		t.Parallel()
		in := []*genai.Content{
			textContent(genai.RoleUser, "run shell check"),
			{Role: genai.RoleModel, Parts: []*genai.Part{{
				FunctionCall: &genai.FunctionCall{
					ID:   "c1",
					Name: "bash",
					Args: map[string]any{"cmd": "curl 'https://ex.test/?a=1&b=2' > out.txt 2>&1"},
				},
			}}},
			{Role: genai.RoleUser, Parts: []*genai.Part{{
				FunctionResponse: &genai.FunctionResponse{
					ID:       "c1",
					Name:     "bash",
					Response: map[string]any{"output": "<ok> a < b && c > d"},
				},
			}}},
		}
		got := flattenTrailingToolLoop(in)
		if len(got) != 3 {
			t.Fatalf("len = %d, want 3", len(got))
		}
		callText := got[1].Parts[0].Text
		respText := got[2].Parts[0].Text
		if !strings.Contains(callText, "a=1&b=2' > out.txt 2>&1") {
			t.Errorf("flattened call text = %q, want literal >, &", callText)
		}
		if !strings.Contains(respText, "<ok> a < b && c > d") {
			t.Errorf("flattened response text = %q, want literal <, >, &", respText)
		}
		for _, bad := range []string{`\u003c`, `\u003e`, `\u0026`, "\n]"} {
			if strings.Contains(callText, bad) || strings.Contains(respText, bad) {
				t.Errorf("flattened text contains %q:\n call: %q\n resp: %q", bad, callText, respText)
			}
		}
	})
}

func contentRoles(cs []*genai.Content) []string {
	roles := make([]string, len(cs))
	for i, c := range cs {
		if c != nil {
			roles[i] = c.Role
		}
	}
	return roles
}
