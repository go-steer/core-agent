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
	"bytes"
	"encoding/json"
	"fmt"

	"google.golang.org/genai"
)

// partCarriesData reports whether p has at least one field set from the
// `data` oneof that Vertex requires on every part. A part failing this
// test cannot be sent: the API rejects the whole request with
//
//	contents[N].parts[M].data: required oneof field 'data' must have
//	one initialized field
//
// which is a 400 for the entire call, not a dropped part. One such part
// anywhere in a session's history therefore breaks every caller that
// rebuilds history from the event log — /btw, Compact, and Checkpoint —
// for the life of that session, and since the event is persisted the
// daemon cannot restart its way out of it.
//
// Observed on the #799 GKE smoke run: /btw returned 500 on every call
// and the daemon logged `pending checkpoint failed: ... contents[8]
// .parts[0].data`, repeatedly, from then on. The agentic loop itself
// kept running normally — it does not build its contents through here —
// which is what made this quiet enough to reach a live cluster.
//
// Nil counts as carrying nothing: a nil part marshals to a null array
// element, which the API rejects on the same grounds.
//
// The fields deliberately NOT listed are the ones that annotate a part
// rather than constitute it — Thought, ThoughtSignature, VideoMetadata,
// MediaResolution, PartMetadata. A part holding only those is exactly
// the shape that trips the API. (Thought parts that do carry text are
// dropped separately by normalizeToolPairs, #1624.) Dropping it is safe for both callers
// here: compaction and /btw are one-shot requests, and a thought
// signature is only meaningful for continuing the model's own reasoning
// inside a live turn chain, which neither of these is.
func partCarriesData(p *genai.Part) bool {
	if p == nil {
		return false
	}
	return p.Text != "" ||
		p.InlineData != nil ||
		p.FileData != nil ||
		p.FunctionCall != nil ||
		p.FunctionResponse != nil ||
		p.ExecutableCode != nil ||
		p.CodeExecutionResult != nil ||
		p.ToolCall != nil ||
		p.ToolResponse != nil
}

// normalizeToolPairs makes a raw event-content slice safe to send as
// model contents (#541). The internal history builders
// (summarizerHistory, sessionHistory) feed event contents verbatim,
// with none of the call/response rearrangement ADK's contents
// processor applies on the main turn path — but providers enforce the
// same two invariants everywhere:
//
//   - every functionCall must be answered, and
//   - its functionResponse must follow immediately (the #537 tail
//     repair appends its synthesized response at the history tail,
//     arbitrarily far from the call it answers).
//
// Normalization:
//
//   - a content holding only functionResponse parts is withheld from
//     its original position and re-emitted directly after the content
//     holding its matching functionCall;
//   - functionCall parts with no response anywhere are stripped (the
//     surrounding text parts survive);
//   - functionResponse parts whose call appears nowhere are dropped
//     at part level (surrounding text parts survive here too);
//   - parts carrying no `data` oneof member at all — including nil
//     parts and annotation-only parts such as a bare thought
//     signature — are dropped, because Vertex rejects the entire
//     request over one of them (see partCarriesData);
//   - thought parts are dropped (#1624). Both callers send the history
//     under a different system prompt and tool set than the turns that
//     produced it, and Claude 5.5 binds each replayed thinking block to
//     the system prompt and tools it was made under, so one such block
//     fails the whole request with "bound to a different conversation".
//     Neither call continues the model's reasoning. The cost is that the
//     summarizer no longer sees thought text (Claude's summarized
//     display, Gemini thought summaries); a failed call loses more, and
//     stripping thinking is the API's own documented recovery. A thought
//     part that also carries a tool call or response is kept, so pass 1's
//     pairing stays true;
//   - contents left with zero parts are dropped.
//
// Pairing is by call ID when present. Empty-ID calls and responses —
// a real shape in replayed Gemini-origin histories (#367) — pair
// positionally by tool name + instance order, mirroring the Anthropic
// converter's name/order fallback, so `call("") resp("") call("")
// resp("")` stays two pairs instead of collapsing into one.
//
// Contents are shallow-copied when parts are filtered; the originals
// — which alias live event contents — are never mutated. Fully
// paired, adjacent histories come out pointer-identical.
//
// Known limitation: duplicate non-empty call IDs (impossible in
// committed ADK histories) pair as a set, so extra instances go
// unanswered.
func normalizeToolPairs(contents []*genai.Content) []*genai.Content {
	// Pass 1: assign each tool part a pairing key. Non-empty IDs key
	// as "id:<ID>". Empty IDs key as "nk:<name>#<instance>", counting
	// call and response instances independently in content order so
	// the k-th anonymous call of a tool pairs with the k-th anonymous
	// response of the same tool.
	callSeq := map[string]int{}
	respSeq := map[string]int{}
	keyFor := func(id, name string, seq map[string]int) string {
		if id != "" {
			return "id:" + id
		}
		k := fmt.Sprintf("nk:%s#%d", name, seq[name])
		seq[name]++
		return k
	}
	partKeys := make([][]string, len(contents))
	callKeys := map[string]bool{}
	respLoc := map[string][]int{} // key → content indices holding the response
	for i, c := range contents {
		if c == nil {
			continue
		}
		partKeys[i] = make([]string, len(c.Parts))
		for j, p := range c.Parts {
			switch {
			case p == nil:
			case p.FunctionCall != nil:
				k := keyFor(p.FunctionCall.ID, p.FunctionCall.Name, callSeq)
				partKeys[i][j] = k
				callKeys[k] = true
			case p.FunctionResponse != nil:
				k := keyFor(p.FunctionResponse.ID, p.FunctionResponse.Name, respSeq)
				partKeys[i][j] = k
				respLoc[k] = append(respLoc[k], i)
			}
		}
	}
	answered := func(key string) bool { return len(respLoc[key]) > 0 }

	// filter returns content i with unanswered calls and orphaned
	// responses stripped, plus the kept call keys (in part order) and
	// whether any response part survived. Shallow-copies only when a
	// part is actually dropped.
	filter := func(i int) (kept *genai.Content, keptCalls []string, hasResp bool) {
		c := contents[i]
		drop := func(j int) bool {
			p := c.Parts[j]
			if !partCarriesData(p) || (p.Thought && p.FunctionCall == nil && p.FunctionResponse == nil) {
				return true
			}
			if p.FunctionCall != nil && !answered(partKeys[i][j]) {
				return true
			}
			if p.FunctionResponse != nil && !callKeys[partKeys[i][j]] {
				return true
			}
			return false
		}
		anyDrop := false
		for j := range c.Parts {
			if drop(j) {
				anyDrop = true
				break
			}
		}
		kept = c
		if anyDrop {
			cc := *c
			cc.Parts = nil
			for j, p := range c.Parts {
				if drop(j) {
					continue
				}
				cc.Parts = append(cc.Parts, p)
			}
			kept = &cc
		}
		for j, p := range c.Parts {
			if p == nil || drop(j) {
				continue
			}
			if p.FunctionCall != nil {
				keptCalls = append(keptCalls, partKeys[i][j])
			}
			if p.FunctionResponse != nil {
				hasResp = true
			}
		}
		return kept, keptCalls, hasResp
	}

	out := make([]*genai.Content, 0, len(contents))
	emitted := make([]bool, len(contents))
	// emit appends content i's filtered form and pulls each of its
	// kept calls' response contents in right behind it, iteratively
	// (a pulled content may itself carry calls — degenerate mixed
	// shapes — whose responses are then pulled in turn).
	emit := func(i int) {
		work := []int{i}
		for len(work) > 0 {
			idx := work[0]
			work = work[1:]
			if emitted[idx] {
				continue
			}
			emitted[idx] = true
			kept, keptCalls, _ := filter(idx)
			if len(kept.Parts) > 0 {
				out = append(out, kept)
			}
			for _, k := range keptCalls {
				for _, ri := range respLoc[k] {
					if !emitted[ri] {
						work = append(work, ri)
					}
				}
			}
		}
	}
	for i, c := range contents {
		if c == nil || emitted[i] {
			continue
		}
		_, keptCalls, hasResp := filter(i)
		if hasResp && len(keptCalls) == 0 {
			// Response-bearing content with no calls of its own: it is
			// emitted behind its matching call, never from here. (Its
			// call always exists — a kept response implies an answered,
			// kept call — so it cannot be stranded.)
			continue
		}
		emit(i)
	}
	return out
}

// flattenTrailingToolLoop rewrites any trailing open tool-use/tool-result
// chain in contents into plain text messages (#1650).
//
// AskSideQuestion (/btw) and runSummarizer (Compact / Checkpoint) replay
// session history after normalizeToolPairs has stripped thought parts
// (#1624). When that history ends inside an open tool loop — for example
// /btw mid-turn after a committed tool response, or compaction/checkpoint
// after a #537 tail repair or #1298 in-turn context cut — the final
// assistant turn starts with tool_use and carries no thinking or
// redacted_thinking block. With thinking enabled (and Claude Opus 5.5
// always thinks), Anthropic rejects that shape with 400
// "Expected thinking or redacted_thinking, but found tool_use" even when
// a user question is appended (the API merges consecutive user turns into
// one message starting with tool_result).
//
// Flattening the trailing tool exchange to plain text closes the open
// tool loop without discarding what the tools were called with or what
// they returned — crucial when the entire history is a single open tool
// loop and there is no earlier completed assistant text turn to cut back
// to. Earlier closed tool loops (followed by a plain-text model turn) are
// left untouched.
//
// Kept separate from normalizeToolPairs because mechanicalCompact reads
// summarizerHistory without calling an LLM and relies on FunctionCall
// parts for its call ledger and on FunctionResponse parts so tool outputs
// stay dropped from the literal digest.
//
// Input contents and their Parts slices are never mutated. When the
// history does not end in an open tool loop, contents is returned
// unchanged.
func flattenTrailingToolLoop(contents []*genai.Content) []*genai.Content {
	start, ok := trailingToolLoopSpan(contents)
	if !ok {
		return contents
	}
	out := make([]*genai.Content, start, len(contents))
	copy(out, contents[:start])
	// ownedFrom is the lowest index in out whose *genai.Content (and its
	// Parts slice) was freshly allocated by this function and is safe to
	// append to in place. Any index < ownedFrom aliases an input Content
	// and must be shallow-copied before merging.
	ownedFrom := start
	for _, c := range contents[start:] {
		if c == nil || !validGenaiRole(c.Role) {
			// roleSanitizingLLM drops invalid-role audit rows before any
			// provider sees the request; omit them from the rewritten
			// suffix so they cannot split same-role coalescing or sit on
			// the tail ahead of appendUserText.
			continue
		}
		flat := flattenToolContent(c)
		if len(flat.Parts) == 0 {
			continue
		}
		prevIdx := lastValidRoleIndex(out)
		if prevIdx >= 0 && out[prevIdx].Role == flat.Role && !hasToolPart(out[prevIdx]) {
			// Drop any invalid-role audit rows that sat between the
			// preceding same-role content and this flattened content so
			// coalescing holds after roleSanitizingLLM runs.
			out = out[:prevIdx+1]
			if prevIdx < ownedFrom {
				prev := out[prevIdx]
				merged := *prev
				merged.Parts = make([]*genai.Part, len(prev.Parts)+len(flat.Parts))
				copy(merged.Parts, prev.Parts)
				copy(merged.Parts[len(prev.Parts):], flat.Parts)
				out[prevIdx] = &merged
				ownedFrom = prevIdx
			} else {
				out[prevIdx].Parts = append(out[prevIdx].Parts, flat.Parts...)
			}
			continue
		}
		out = append(out, flat)
	}
	return out
}

func lastValidRoleIndex(contents []*genai.Content) int {
	for i := len(contents) - 1; i >= 0; i-- {
		if contents[i] != nil && validGenaiRole(contents[i].Role) {
			return i
		}
	}
	return -1
}

// trailingToolLoopSpan reports the starting index of a trailing open tool
// loop in contents, or (0, false) when contents does not end in one.
//
// Trailing plain-text user contents are skipped when locating the tail
// because Anthropic merges consecutive user turns onto the preceding
// tool_result. Role-less or invalid-role audit contents are ignored
// throughout because roleSanitizingLLM drops them before any provider
// sees the request.
func trailingToolLoopSpan(contents []*genai.Content) (int, bool) {
	tail := len(contents) - 1
	for tail >= 0 {
		c := contents[tail]
		if c == nil || !validGenaiRole(c.Role) {
			tail--
			continue
		}
		if c.Role == genai.RoleUser && !hasToolPart(c) {
			tail--
			continue
		}
		break
	}
	if tail < 0 || !hasToolPart(contents[tail]) {
		return 0, false
	}
	start := tail
	for i := tail - 1; i >= 0; i-- {
		c := contents[i]
		if c == nil || !validGenaiRole(c.Role) {
			continue
		}
		if !hasToolPart(c) {
			break
		}
		start = i
	}
	return start, true
}

func hasToolPart(c *genai.Content) bool {
	if c == nil {
		return false
	}
	for _, p := range c.Parts {
		if p != nil && (p.FunctionCall != nil || p.FunctionResponse != nil) {
			return true
		}
	}
	return false
}

// flattenToolContent returns a freshly allocated Content whose
// FunctionCall and FunctionResponse parts are rendered as plain text
// parts while sibling parts (text, inline data, file data) survive
// unchanged.
func flattenToolContent(c *genai.Content) *genai.Content {
	parts := make([]*genai.Part, 0, len(c.Parts))
	for _, p := range c.Parts {
		switch {
		case p == nil:
		case p.FunctionCall != nil:
			parts = append(parts, &genai.Part{Text: formatToolCallText(p.FunctionCall)})
		case p.FunctionResponse != nil:
			parts = append(parts, &genai.Part{Text: formatToolResponseText(p.FunctionResponse)})
		default:
			parts = append(parts, p)
		}
	}
	return &genai.Content{Role: c.Role, Parts: parts}
}

func formatToolCallText(fc *genai.FunctionCall) string {
	name := fc.Name
	if name == "" {
		name = "unnamed"
	}
	return fmt.Sprintf("[Tool call: %s(%s)]", name, marshalToolMap(fc.Args))
}

func formatToolResponseText(fr *genai.FunctionResponse) string {
	if fr.Name == "" {
		return fmt.Sprintf("[Tool result: %s]", marshalToolMap(fr.Response))
	}
	return fmt.Sprintf("[Tool result (%s): %s]", fr.Name, marshalToolMap(fr.Response))
}

func marshalToolMap(m map[string]any) string {
	if len(m) == 0 {
		return "{}"
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return fmt.Sprint(m)
	}
	return string(bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}))
}

// appendUserText appends a user text part to contents without mutating
// any input Content or Parts slice. Trailing nil or invalid-role audit
// rows (which roleSanitizingLLM drops before any provider) are skipped
// when locating the tail; when the last valid-role content is already a
// plain RoleUser content (for example after flattenTrailingToolLoop turns
// a trailing tool_result into text, or after an aborted turn that ended
// on a user prompt), the text is merged into a shallow copy of that
// content so providers keep seeing alternating roles.
func appendUserText(contents []*genai.Content, text string) []*genai.Content {
	part := &genai.Part{Text: text}
	lastIdx := lastValidRoleIndex(contents)
	if lastIdx >= 0 && contents[lastIdx].Role == genai.RoleUser && !hasToolPart(contents[lastIdx]) {
		prev := contents[lastIdx]
		merged := *prev
		merged.Parts = make([]*genai.Part, len(prev.Parts)+1)
		copy(merged.Parts, prev.Parts)
		merged.Parts[len(prev.Parts)] = part
		out := make([]*genai.Content, lastIdx+1)
		copy(out, contents[:lastIdx])
		out[lastIdx] = &merged
		return out
	}
	out := make([]*genai.Content, lastIdx+2)
	copy(out, contents[:lastIdx+1])
	out[lastIdx+1] = &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{part}}
	return out
}
