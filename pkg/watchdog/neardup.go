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

// Near-duplicate tool-argument detection (#713).
//
// Exact-match loop detectors (repeated-tool-call, alternating-tool-cycle,
// dominant-tool-call) catch identical arguments; repeated-tool-name catches
// 15 consecutive calls to the same tool name regardless of arguments. The
// gap between them is the #713 failure mode: a session broadening queries,
// bumping limits/pagination/time windows, or tweaking minor parameters on
// the same tool — often with occasional other reads interleaved (resetting
// repeated-tool-name) and slightly varying payloads (evading no-new-state)
// and brief narration between calls (resetting tools-without-text).
//
// NearDuplicateToolCallSignal tracks a sliding window of recent tool calls
// and alerts (SeverityWarn) when one tool accumulates a cluster of
// near-duplicate argument variations without making substantive progress.
//
// Two deliberate false-positive guards keep legitimate work quiet:
//
//   - Target-identity guard: two calls that specify different values for
//     an identifying target key (path, file_path, name, pod, namespace,
//     kind, id, or base URL) are never near-duplicates, even when shared
//     options (limit, offset, cluster) are identical. Sweeping 12 distinct
//     files or 12 distinct pods scores 0.0.
//   - Weighted structural + camelCase/snake_case token Jaccard: pagination
//     and formatting modifiers (limit, page_token, since, tail, timeout,
//     glob, …) carry weight 0.25, query filters (filter, label_selector,
//     field_selector) carry weight 0.50, and substantive keys (including
//     file slice coordinates offset/start_line/end_line, pattern, command,
//     old_str/new_str) carry weight 1.0. Sequential non-overlapping file
//     pagination and distinct edits in one file stay well below 0.75.

package watchdog

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Default tuning for NearDuplicateToolCallSignal (#713). Exported so
// operators constructing a custom signal list can see the defaults.
const (
	DefaultNearDuplicateWindow     = 12
	DefaultNearDuplicateThreshold  = 7
	DefaultNearDuplicateSimilarity = 0.75
	DefaultNearDuplicateDeferRun   = DefaultRepeatThreshold
	DefaultNearDuplicateDeferCycle = DefaultCycleMaxPeriod
	DefaultNearDuplicateDeferDom   = DefaultDominantThreshold
)

// nearDupExemptTools mirrors stallExemptTools: wait_and_verify is the
// runtime's bounded polling primitive and must not trip heuristic loops.
var nearDupExemptTools = map[string]bool{
	"wait_and_verify": true,
}

// NearDuplicateToolCallSignal trips when Threshold of the last Window tool
// calls target the same tool with near-duplicate arguments (pairwise
// similarity >= Similarity) without intervening substantive progress (#713).
//
// Severity is Warn, never Critical: fuzzy similarity cannot prove two
// calls are redundant in the way exact-arg detectors do, so halting on it
// would risk interrupting legitimate deep sweeps. Under --watchdog=feedback
// and --watchdog=enforce its Guidance is still injected into the model's
// next turn, and operators see both the log line and watchdog-alert event.
type NearDuplicateToolCallSignal struct {
	Window           int
	Threshold        int
	Similarity       float64
	DeferRun         int
	DeferCyclePeriod int
	DeferDominant    int

	history    []nearDupEntry
	hasTripped bool
	tripped    string // tool name already alerted on for the active cluster
}

// nearDupMaxArgBytes bounds per-call argument parsing and retention in
// NearDuplicateToolCallSignal's sliding window so oversized payloads
// (for example a multi-megabyte file write) never blow up memory or
// tokenization cost. Exact-match detectors still cover identical large
// calls; oversized entries simply do not participate in fuzzy clustering.
const nearDupMaxArgBytes = 16 * 1024

type nearDupEntry struct {
	name      string
	key       string // name + "\x00" + canonicalArgs(args)
	raw       string // raw args (empty when oversized)
	args      string // truncated raw args for alert text
	parsed    parsedNearDupArgs
	oversized bool
}

type parsedNearDupArgs struct {
	isObj     bool
	flat      map[string]string
	tokens    map[string]map[string]struct{}
	rawTokens map[string]struct{}
}

// NewNearDuplicateToolCallSignal constructs a near-duplicate tool-argument
// detector with default deference to the exact-match loop detectors.
// Invalid parameters are clamped to safe minimums (window >= 2,
// 2 <= threshold <= window, 0 < similarity <= 1).
func NewNearDuplicateToolCallSignal(window, threshold int, similarity float64) *NearDuplicateToolCallSignal {
	if window < 2 {
		window = 2
	}
	if threshold < 2 {
		threshold = 2
	}
	if threshold > window {
		threshold = window
	}
	if similarity <= 0 || similarity > 1 {
		similarity = DefaultNearDuplicateSimilarity
	}
	return &NearDuplicateToolCallSignal{
		Window:           window,
		Threshold:        threshold,
		Similarity:       similarity,
		DeferRun:         DefaultNearDuplicateDeferRun,
		DeferCyclePeriod: DefaultNearDuplicateDeferCycle,
		DeferDominant:    DefaultNearDuplicateDeferDom,
	}
}

// Name implements Signal.
func (s *NearDuplicateToolCallSignal) Name() string { return "near-duplicate-tool-call" }

// Reset implements Signal.
func (s *NearDuplicateToolCallSignal) Reset() {
	s.history = nil
	s.hasTripped = false
	s.tripped = ""
}

// ObserveToolResult implements SignalResultObserver. Substantive forward
// progress clears the sliding window and re-arms the signal so a later
// exploratory spin after making progress is evaluated fresh.
func (s *NearDuplicateToolCallSignal) ObserveToolResult(tr ToolResult) *Alert {
	if isProgressResult(tr) {
		s.Reset()
	}
	return nil
}

// ObserveToolCall implements Signal.
func (s *NearDuplicateToolCallSignal) ObserveToolCall(tc ToolCall) *Alert {
	if nearDupExemptTools[tc.Name] {
		return nil
	}
	entry := nearDupEntry{
		name: tc.Name,
		args: truncate(tc.Args, argsRetained),
	}
	if len(tc.Args) > nearDupMaxArgBytes {
		sum := sha256.Sum256([]byte(tc.Args))
		entry.key = tc.Name + "\x00sha256:" + hex.EncodeToString(sum[:16])
		entry.oversized = true
	} else {
		entry.key = tc.Name + "\x00" + canonicalArgs(tc.Args)
		entry.raw = tc.Args
		entry.parsed = parseNearDupArgs(tc.Args)
	}
	s.history = append(s.history, entry)
	if len(s.history) > s.Window {
		s.history = s.history[len(s.history)-s.Window:]
	}

	anchor, count, distinct := s.largestCluster()
	if count < s.Threshold {
		s.hasTripped = false
		s.tripped = ""
		return nil
	}
	if s.deferred(anchor.name, distinct) {
		return nil
	}
	if s.hasTripped && s.tripped == anchor.name {
		return nil
	}
	s.hasTripped = true
	s.tripped = anchor.name

	toolName := anchor.name
	if toolName == "" {
		toolName = "unnamed tool"
	}
	return &Alert{
		Signal:   s.Name(),
		Severity: SeverityWarn,
		Reason: fmt.Sprintf(
			"agent has called %s %d of the last %d tool calls with near-duplicate arguments (%d distinct variations) — possible broadening or parameter-tweaking loop without convergence. Example args: %s. This does not halt the agent; if it is spinning, consider /interrupt or tightening safety.progress_guard.max_cost_usd.",
			toolName, count, len(s.history), distinct, anchor.args,
		),
		Guidance: fmt.Sprintf(
			"%d of your last %d tool calls were near-duplicate variations of %s (%d slightly different parameter sets, e.g. %s). Tweaking filters, limits, or wording on the same query repeatedly rarely converges. Use the information you already gathered, switch to a fundamentally different action, or stop calling tools and report what you found and what is blocking you.",
			count, len(s.history), toolName, distinct, anchor.args,
		),
	}
}

// largestCluster finds the largest target-consistent near-duplicate cluster
// in s.history (edges connect same-tool calls with similarity >= Similarity),
// returning its seed member as the anchor, total member count, and count of
// distinct non-equivalent argument forms inside the cluster.
//
// Connected-component growth (rather than star-clustering around a single
// anchor) catches gradual query broadening where each step is >= Similarity
// to the previous one even if the first and last calls drifted further apart,
// while enforcing pairwise target-identity compatibility across all admitted
// members so a single target-omitting call (or bare relative filename) cannot
// bridge calls targeting distinct resources into one cluster.
func (s *NearDuplicateToolCallSignal) largestCluster() (anchor nearDupEntry, bestCount, bestDistinct int) {
	for start := range s.history {
		if s.history[start].oversized {
			continue
		}
		members := s.growCluster(start)
		if len(members) > bestCount {
			anchor = s.history[start]
			bestCount = len(members)
			bestDistinct = countDistinctArgVariants(members)
		}
	}
	return anchor, bestCount, bestDistinct
}

func (s *NearDuplicateToolCallSignal) growCluster(start int) []nearDupEntry {
	n := len(s.history)
	inCluster := make([]bool, n)
	inCluster[start] = true
	queue := []int{start}
	members := make([]nearDupEntry, 0, n)
	members = append(members, s.history[start])
	for head := 0; head < len(queue); head++ {
		ce := s.history[queue[head]]
		for next := 0; next < n; next++ {
			if inCluster[next] || s.history[next].oversized || s.history[next].name != ce.name {
				continue
			}
			ne := s.history[next]
			if nearDupSimilarity(ce.parsed, ne.parsed, ce.raw, ne.raw) < s.Similarity {
				continue
			}
			if !compatibleWithCluster(members, ne) {
				continue
			}
			inCluster[next] = true
			queue = append(queue, next)
			members = append(members, ne)
		}
	}
	return members
}

func compatibleWithCluster(members []nearDupEntry, cand nearDupEntry) bool {
	if !cand.parsed.isObj {
		return true
	}
	for _, m := range members {
		if m.parsed.isObj && differsOnTargetIdentity(m.parsed.flat, cand.parsed.flat) {
			return false
		}
	}
	return true
}

// countDistinctArgVariants counts equivalence classes under argsEquivalent so
// path-spelling variants ("main.go" vs "/workspace/main.go") count as one
// exact form rather than distinct near-duplicate variations.
func countDistinctArgVariants(members []nearDupEntry) int {
	reps := make([]string, 0, len(members))
	for _, m := range members {
		matched := false
		for _, r := range reps {
			if argsEquivalent(r, m.raw) {
				matched = true
				break
			}
		}
		if !matched {
			reps = append(reps, m.raw)
		}
	}
	return len(reps)
}

// deferred reports whether an exact-match detector already owns the window,
// preserving the package's one-behavior-one-alert invariant.
func (s *NearDuplicateToolCallSignal) deferred(toolName string, distinct int) bool {
	deferAny := s.DeferRun > 0 || s.DeferDominant > 0 || s.DeferCyclePeriod >= 2
	if deferAny && distinct < 2 {
		// Pure exact-match cluster — owned by repeated-tool-call /
		// alternating-tool-cycle / dominant-tool-call.
		return true
	}
	if s.DeferRun > 0 && s.longestExactRun(toolName) >= s.DeferRun {
		return true
	}
	if s.DeferDominant > 0 && s.maxExactCount(toolName) >= s.DeferDominant {
		return true
	}
	if s.DeferCyclePeriod >= 2 {
		keys := make([]string, len(s.history))
		for i, c := range s.history {
			keys[i] = c.key
		}
		for p := 2; p <= s.DeferCyclePeriod; p++ {
			need := p * DefaultCycleRepeats
			if len(keys) < need {
				continue
			}
			tail := keys[len(keys)-need:]
			if blockRepeats(tail, p) && !uniform(tail[:p]) {
				return true
			}
		}
	}
	return false
}

func (s *NearDuplicateToolCallSignal) longestExactRun(toolName string) int {
	best, run := 0, 0
	var prev nearDupEntry
	for _, c := range s.history {
		if c.name != toolName {
			run = 0
			prev = nearDupEntry{}
			continue
		}
		same := false
		if run > 0 {
			if prev.oversized || c.oversized {
				same = prev.key == c.key
			} else {
				same = argsEquivalent(prev.raw, c.raw)
			}
		}
		if same {
			run++
		} else {
			run = 1
			prev = c
		}
		if run > best {
			best = run
		}
	}
	return best
}

func (s *NearDuplicateToolCallSignal) maxExactCount(toolName string) int {
	counts := make(map[string]int, len(s.history))
	best := 0
	for _, c := range s.history {
		if c.name != toolName {
			continue
		}
		counts[c.key]++
		if counts[c.key] > best {
			best = counts[c.key]
		}
	}
	return best
}

// parseNearDupArgs parses a JSON object into flattened key/value pairs and
// pre-computed token sets, or tokenizes raw non-object args.
func parseNearDupArgs(args string) parsedNearDupArgs {
	if args == "" {
		return parsedNearDupArgs{}
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(args), &m); err != nil || m == nil {
		return parsedNearDupArgs{rawTokens: tokenizeNearDup(args)}
	}
	flat := make(map[string]string, len(m))
	flattenNearDupMap("", m, flat)
	tokens := make(map[string]map[string]struct{}, len(flat))
	for k, v := range flat {
		tokens[k] = tokenizeNearDup(v)
	}
	return parsedNearDupArgs{
		isObj:  true,
		flat:   flat,
		tokens: tokens,
	}
}

func flattenNearDupMap(prefix string, m map[string]any, out map[string]string) {
	for k, v := range m {
		fullKey := k
		if prefix != "" {
			fullKey = prefix + "." + k
		}
		switch tv := v.(type) {
		case map[string]any:
			if len(tv) == 0 {
				out[fullKey] = "{}"
			} else {
				flattenNearDupMap(fullKey, tv, out)
			}
		case []any:
			parts := make([]string, 0, len(tv))
			for _, elem := range tv {
				parts = append(parts, scalarNearDupString(elem))
			}
			sort.Strings(parts)
			out[fullKey] = strings.Join(parts, ",")
		case string:
			if pathishKey(leafKey(fullKey)) && tv != "" {
				tv = path.Clean(tv)
			}
			out[fullKey] = tv
		default:
			out[fullKey] = scalarNearDupString(v)
		}
	}
}

func scalarNearDupString(v any) string {
	switch tv := v.(type) {
	case nil:
		return ""
	case string:
		return tv
	case bool:
		return strconv.FormatBool(tv)
	case float64:
		return strconv.FormatFloat(tv, 'f', -1, 64)
	default:
		b, err := json.Marshal(tv)
		if err != nil {
			return fmt.Sprint(tv)
		}
		return string(b)
	}
}

// nearDupSimilarity computes a structural + token similarity score in [0, 1]
// between two calls to the same tool.
func nearDupSimilarity(a, b parsedNearDupArgs, rawA, rawB string) float64 {
	if argsEquivalent(rawA, rawB) {
		return 1.0
	}
	if !a.isObj || !b.isObj {
		// Require at least 2 tokens on each side so single-token opaque
		// strings (like the 16-char hex digests in testdata/corpus) never
		// fuzzily match.
		if len(a.rawTokens) < 2 || len(b.rawTokens) < 2 {
			return 0
		}
		return tokenJaccard(a.rawTokens, b.rawTokens)
	}
	if len(a.flat) == 0 && len(b.flat) == 0 {
		return 1.0
	}
	if len(a.flat) == 0 || len(b.flat) == 0 {
		return 0
	}
	if differsOnTargetIdentity(a.flat, b.flat) {
		return 0
	}

	var matched, total float64
	for k, va := range a.flat {
		w := nearDupKeyWeight(k)
		total += w
		vb, ok := b.flat[k]
		if !ok {
			continue
		}
		matched += w * nearDupValueSimilarity(k, va, vb, a.tokens[k], b.tokens[k])
	}
	for k := range b.flat {
		if _, ok := a.flat[k]; !ok {
			total += nearDupKeyWeight(k)
		}
	}
	if total == 0 {
		return 0
	}
	return matched / total
}

func nearDupValueSimilarity(k, va, vb string, ta, tb map[string]struct{}) float64 {
	if va == vb {
		return 1.0
	}
	if pathishKey(leafKey(k)) && pathSuffixEquivalent(va, vb) {
		return 1.0
	}
	return tokenJaccard(ta, tb)
}

// differsOnTargetIdentity reports whether two JSON argument maps specify
// different non-empty values for any identifying target key (file path,
// resource name, pod, namespace, kind, id, or base URL without query).
// When true, the calls operate on distinct targets and are not near-duplicates.
func differsOnTargetIdentity(fa, fb map[string]string) bool {
	for k, va := range fa {
		vb, ok := fb[k]
		if !ok || va == "" || vb == "" {
			continue
		}
		leaf := leafKey(k)
		if isURLIdentityKey(leaf) {
			if baseURLWithoutQuery(va) != baseURLWithoutQuery(vb) {
				return true
			}
			continue
		}
		if !isTargetIdentityKey(leaf) {
			continue
		}
		if pathishKey(leaf) {
			if !pathSuffixEquivalent(va, vb) {
				return true
			}
			continue
		}
		if va != vb {
			return true
		}
	}
	return false
}

func leafKey(k string) string {
	if idx := strings.LastIndexByte(k, '.'); idx >= 0 {
		k = k[idx+1:]
	}
	return strings.ToLower(k)
}

func isURLIdentityKey(leaf string) bool {
	switch leaf {
	case "url", "uri", "endpoint":
		return true
	}
	return false
}

func baseURLWithoutQuery(raw string) string {
	if idx := strings.IndexAny(raw, "?#"); idx >= 0 {
		return raw[:idx]
	}
	return raw
}

func isTargetIdentityKey(leaf string) bool {
	switch leaf {
	case "path", "file_path", "filepath", "file", "filename",
		"target", "source", "src", "destination", "dst",
		"name", "resource_name", "pod", "pod_name", "container",
		"deployment", "service", "node", "id", "resource_id",
		"session_id", "kind", "resource_type", "namespace",
		"cluster", "cluster_name", "project", "project_id":
		return true
	}
	return false
}

// nearDupKeyWeight returns the similarity weight for a flattened argument key.
// Pagination, windowing, and formatting modifiers carry 0.25 so tweaking
// limit/page_token/since/tail/glob on the same target still scores high;
// query-filter keys carry 0.50 so dropping or broadening a filter is caught;
// substantive keys (including file-slice offset/start_line/end_line, pattern,
// command, and edit contents) carry 1.0 so legitimate pagination and distinct
// edits stay below threshold.
func nearDupKeyWeight(k string) float64 {
	switch leafKey(k) {
	case "limit", "page", "page_size", "pagesize", "page_token", "pagetoken",
		"cursor", "next_token", "since", "until", "start_time", "end_time",
		"timeout", "timeout_seconds", "tail", "tail_lines", "max_results",
		"max_items", "format", "output", "sort", "sort_by", "order",
		"verbose", "pretty", "glob", "include", "exclude", "file_type",
		"context", "before", "after", "case_sensitive":
		return 0.25
	case "filter", "label_selector", "field_selector":
		return 0.50
	default:
		return 1.0
	}
}

// tokenizeNearDup splits s into lowercased alphanumeric tokens, breaking on
// non-alphanumeric separators and camelCase transitions so "costCeiling" and
// "cost_ceiling" yield the same tokens {"cost", "ceiling"}.
func tokenizeNearDup(s string) map[string]struct{} {
	runes := []rune(s)
	out := make(map[string]struct{})
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out[strings.ToLower(string(cur))] = struct{}{}
			cur = cur[:0]
		}
	}
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if len(cur) > 0 && unicode.IsUpper(r) {
			prev := runes[i-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return out
}

func tokenJaccard(a, b map[string]struct{}) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 1.0
	}
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for tok := range a {
		if _, ok := b[tok]; ok {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}
