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
// NearDuplicateToolCallSignal tracks a turn-scoped sliding window of recent
// tool calls and alerts (SeverityWarn) when one tool accumulates a cluster of
// near-duplicate argument variations without making substantive progress.
//
// Three deliberate false-positive guards keep legitimate work quiet:
//
//   - Target-identity guard: two calls that specify different values for
//     an identifying target key (any path-shaped key from pathishKey such as
//     path, file_path, dir, directory, folder, cwd; plus root, repo,
//     repository, branch, host, bucket, table, name, pod, namespace,
//     cluster, project, kind, id, agent, peer, location, region, zone, or
//     base URL) are never near-duplicates, even when shared options (limit,
//     offset) or query patterns are identical. Sweeping distinct files,
//     directories, repositories, branches, pods, namespaces, clusters,
//     agents, or regions scores 0.0, and cluster growth enforces pairwise
//     target compatibility across all members.
//   - Primary query-key guard: two calls that specify different values for
//     a primary search/query key (pattern, query, regex, search, q) must
//     share high token similarity (>= 0.85, catching casing/separator
//     rewrites and long-query one-clause tweaks) or they score 0.0, so
//     structured symbol sweeps inside one directory (e.g. "type Foo struct"
//     vs "type Bar struct" vs "type FooHandler struct") stay silent while
//     tweaking secondary filters (glob, include, context_lines, limit,
//     since, offset) around the same query still warns.
//   - Weighted structural + camelCase/snake_case token Jaccard: pagination
//     and formatting modifiers (limit, page_token, since, tail, timeout,
//     glob, context_lines, …) carry weight 0.25, query filters (filter,
//     label_selector, field_selector) carry weight 0.50, primary query
//     keys carry weight 2.0, and other substantive keys (including file
//     slice coordinates offset/start_line/end_line, command, old_str/new_str)
//     carry weight 1.0. Sequential non-overlapping file pagination and
//     distinct edits in one file stay well below 0.75.

package watchdog

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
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
// calls within a turn target the same tool with near-duplicate arguments
// (pairwise similarity >= Similarity) without intervening substantive
// progress (#713).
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

	history         []nearDupEntry
	nextSeq         uint64
	simAdj          [][]bool                // symmetric n x n: same tool && sim >= Similarity
	compat          [][]bool                // symmetric n x n: target-identity compatible
	equiv           [][]bool                // symmetric n x n: parsedArgsEquivalent
	pendingRunBreak bool                    // exempt call seen since last recorded entry
	trippedClusters []trippedNearDupCluster // active alerted clusters keyed by member seq overlap
}

type trippedNearDupCluster struct {
	tool      string
	seqs      map[uint64]struct{}
	targetIDs map[string]string // target-identity constraints (existing keys immutable; missing keys adopted once >= 2 absorbed members share them)
}

// nearDupMaxArgBytes bounds per-call argument parsing and retention in
// NearDuplicateToolCallSignal's sliding window so oversized payloads
// (for example a multi-megabyte file write) never blow up memory or
// tokenization cost. Exact-match detectors still cover identical large
// calls; oversized entries simply do not participate in fuzzy clustering.
const nearDupMaxArgBytes = 16 * 1024

type nearDupEntry struct {
	seq            uint64
	name           string
	key            string // name + "\x00" + canon (or sha256 when oversized)
	parsed         parsedNearDupArgs
	oversized      bool
	runBreakBefore bool // an exempt tool call occurred immediately before this entry
	alerted        bool // already accounted for by an alerted or absorbed cluster
}

// parsedNearDupArgs holds the one-time pre-parsed representation of a tool
// call's arguments so pairwise equivalence, target-identity checks, and
// similarity scoring never re-invoke json.Unmarshal or json.Marshal.
type parsedNearDupArgs struct {
	canon           string
	isObj           bool
	hasPrimaryQuery bool
	topExact        map[string]string
	topPaths        map[string]string
	flat            map[string]string
	tokens          map[string]map[string]struct{}
	targetIDs       map[string]string
	rawTokens       map[string]struct{}
}

// NewNearDuplicateToolCallSignal constructs a near-duplicate tool-argument
// detector with default deference to the exact-match loop detectors.
// Invalid parameters are clamped to safe minimums (window >= 2,
// 2 <= threshold <= window, 0 < similarity <= 1, non-NaN).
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
	if math.IsNaN(similarity) || similarity <= 0 || similarity > 1 {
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
	s.simAdj = nil
	s.compat = nil
	s.equiv = nil
	s.pendingRunBreak = false
	s.trippedClusters = nil
}

// ObserveTurnStart implements SignalTurnObserver. Near-duplicate detection
// is scoped to a single turn (matching NoNewStateSignal and PlanChurnSignal)
// so a monitoring daemon running a handful of periodic read-only checks per
// wake does not accumulate across wakes into a false Warn (#713).
func (s *NearDuplicateToolCallSignal) ObserveTurnStart() { s.Reset() }

// ObserveToolResult implements SignalResultObserver. Substantive forward
// progress clears the sliding window and re-arms the signal so a later
// exploratory spin after making progress is evaluated fresh.
func (s *NearDuplicateToolCallSignal) ObserveToolResult(tr ToolResult) *Alert {
	if isProgressResult(tr) {
		s.Reset()
	}
	return nil
}

// ensureDefaults clamps invalid or zero-value fields so a struct literal
// (&NearDuplicateToolCallSignal{}) behaves safely with default parameters
// rather than panicking on an empty sliding window.
func (s *NearDuplicateToolCallSignal) ensureDefaults() {
	if s.Window <= 0 {
		s.Window = DefaultNearDuplicateWindow
	} else if s.Window < 2 {
		s.Window = 2
	}
	if s.Threshold <= 0 {
		s.Threshold = DefaultNearDuplicateThreshold
	} else if s.Threshold < 2 {
		s.Threshold = 2
	}
	if s.Threshold > s.Window {
		s.Threshold = s.Window
	}
	if math.IsNaN(s.Similarity) || s.Similarity <= 0 || s.Similarity > 1 {
		s.Similarity = DefaultNearDuplicateSimilarity
	}
}

// ObserveToolCall implements Signal.
func (s *NearDuplicateToolCallSignal) ObserveToolCall(tc ToolCall) *Alert {
	s.ensureDefaults()
	if nearDupExemptTools[tc.Name] {
		// Keep exempt calls out of the sliding window and fuzzy membership,
		// but mark a run boundary so longestExactRun agrees with
		// RepeatedToolCallSignal when wait_and_verify interrupts a run.
		s.pendingRunBreak = true
		return nil
	}
	entry := buildNearDupEntry(tc, s.pendingRunBreak)
	s.pendingRunBreak = false
	s.appendEntry(entry)

	indices, distinct := s.nextUnalertedCluster()
	if len(indices) == 0 {
		return nil
	}
	seqs := make(map[uint64]struct{}, len(indices))
	for _, idx := range indices {
		s.history[idx].alerted = true
		seqs[s.history[idx].seq] = struct{}{}
	}
	s.trippedClusters = append(s.trippedClusters, trippedNearDupCluster{
		tool:      s.history[indices[0]].name,
		seqs:      seqs,
		targetIDs: clusterTargetIDs(s.history, indices),
	})

	anchor := s.history[indices[0]]
	return formatNearDupAlert(s.Name(), anchor, len(indices), len(s.history), distinct)
}

func buildNearDupEntry(tc ToolCall, runBreakBefore bool) nearDupEntry {
	entry := nearDupEntry{
		name:           tc.Name,
		runBreakBefore: runBreakBefore,
	}
	if len(tc.Args) > nearDupMaxArgBytes {
		sum := sha256.Sum256([]byte(tc.Args))
		entry.key = tc.Name + "\x00sha256:" + hex.EncodeToString(sum[:16])
		entry.oversized = true
		return entry
	}
	entry.parsed = parseNearDupArgs(tc.Args)
	entry.key = tc.Name + "\x00" + entry.parsed.canon
	return entry
}

func formatNearDupAlert(signalName string, anchor nearDupEntry, count, windowLen, distinct int) *Alert {
	toolName := anchor.name
	if toolName == "" {
		toolName = "unnamed tool"
	}
	keys := formatNearDupArgKeys(anchor)
	if distinct < 2 {
		keysClause := ""
		if keys != "" {
			keysClause = fmt.Sprintf(" (argument keys: %s)", keys)
		}
		return &Alert{
			Signal:   signalName,
			Severity: SeverityWarn,
			Reason: fmt.Sprintf(
				"agent has called %s %d of the last %d tool calls with identical arguments%s — possible loop without convergence. This does not halt the agent; if it is spinning, consider /interrupt or tightening safety.progress_guard.max_cost_usd.",
				toolName, count, windowLen, keysClause,
			),
			Guidance: fmt.Sprintf(
				"%d of your last %d tool calls were identical calls to %s%s. Repeating the same query rarely converges. Use the information you already gathered, switch to a fundamentally different action, or stop calling tools and report what you found and what is blocking you.",
				count, windowLen, toolName, keysClause,
			),
		}
	}
	keysClause := ""
	if keys != "" {
		keysClause = fmt.Sprintf("; argument keys: %s", keys)
	}
	return &Alert{
		Signal:   signalName,
		Severity: SeverityWarn,
		Reason: fmt.Sprintf(
			"agent has called %s %d of the last %d tool calls with near-duplicate arguments (%d distinct variations%s) — possible broadening or parameter-tweaking loop without convergence. This does not halt the agent; if it is spinning, consider /interrupt or tightening safety.progress_guard.max_cost_usd.",
			toolName, count, windowLen, distinct, keysClause,
		),
		Guidance: fmt.Sprintf(
			"%d of your last %d tool calls were near-duplicate variations of %s (%d slightly different parameter sets%s). Tweaking filters, limits, or wording on the same query repeatedly rarely converges. Use the information you already gathered, switch to a fundamentally different action, or stop calling tools and report what you found and what is blocking you.",
			count, windowLen, toolName, distinct, keysClause,
		),
	}
}

// formatNearDupArgKeys returns a bounded, sorted summary of safe top-level
// JSON argument key names — never raw argument values — so alert text sent on
// broadcast watchdog-alert SSE frames, stderr logs, and model feedback cannot
// echo credentials or tokens carried inside looped tool calls (#713).
func formatNearDupArgKeys(entry nearDupEntry) string {
	if entry.oversized || !entry.parsed.isObj {
		return ""
	}
	n := len(entry.parsed.topExact) + len(entry.parsed.topPaths)
	if n == 0 {
		return ""
	}
	keys := make([]string, 0, n)
	for k := range entry.parsed.topExact {
		if isSafeArgKeyName(k) {
			keys = append(keys, k)
		}
	}
	for k := range entry.parsed.topPaths {
		if isSafeArgKeyName(k) {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	const maxShown = 8
	if len(keys) > maxShown {
		return strings.Join(keys[:maxShown], ", ") + fmt.Sprintf(", +%d more", len(keys)-maxShown)
	}
	return strings.Join(keys, ", ")
}

func isSafeArgKeyName(k string) bool {
	if len(k) == 0 || len(k) > 40 {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.'
		if !ok {
			return false
		}
	}
	return true
}

// appendEntry adds entry to the bounded sliding window and incrementally
// updates the symmetric pairwise matrices in O(Window) pair comparisons.
func (s *NearDuplicateToolCallSignal) appendEntry(entry nearDupEntry) {
	s.nextSeq++
	entry.seq = s.nextSeq
	if len(s.history) >= s.Window && len(s.history) > 0 {
		s.history = s.history[1:]
		s.simAdj = dropOldestMatrixEntry(s.simAdj)
		s.compat = dropOldestMatrixEntry(s.compat)
		s.equiv = dropOldestMatrixEntry(s.equiv)
	}
	idx := len(s.history)
	s.history = append(s.history, entry)
	n := idx + 1
	simRow := make([]bool, n)
	compatRow := make([]bool, n)
	equivRow := make([]bool, n)
	simRow[idx] = !entry.oversized
	compatRow[idx] = true
	equivRow[idx] = true

	for i := 0; i < idx; i++ {
		prev := s.history[i]
		eq := entriesEquivalent(prev, entry)
		comp := entriesTargetCompatible(prev, entry)
		simOK := !prev.oversized && !entry.oversized && prev.name == entry.name &&
			(eq || (comp && nearDupSimilarityParsed(prev.parsed, entry.parsed) >= s.Similarity))

		s.simAdj[i] = append(s.simAdj[i], simOK)
		s.compat[i] = append(s.compat[i], comp)
		s.equiv[i] = append(s.equiv[i], eq)
		simRow[i] = simOK
		compatRow[i] = comp
		equivRow[i] = eq
	}
	s.simAdj = append(s.simAdj, simRow)
	s.compat = append(s.compat, compatRow)
	s.equiv = append(s.equiv, equivRow)
}

func dropOldestMatrixEntry(m [][]bool) [][]bool {
	m = m[1:]
	for i := range m {
		m[i] = m[i][1:]
	}
	return m
}

func entriesEquivalent(a, b nearDupEntry) bool {
	if a.oversized || b.oversized {
		return a.key == b.key
	}
	return parsedArgsEquivalent(a.parsed, b.parsed)
}

func entriesTargetCompatible(a, b nearDupEntry) bool {
	if a.oversized || b.oversized || !a.parsed.isObj || !b.parsed.isObj {
		return true
	}
	return !differsOnTargetIdentity(a.parsed.targetIDs, b.parsed.targetIDs)
}

// nextUnalertedCluster first refreshes active tripped-cluster latches and
// absorbs matching calls (marking their entries alerted so bare-path or
// target-omitting continuations cannot later be recycled into spurious
// singleton alerts for distinct targets), prunes tripped clusters that
// dropped below Threshold, and then searches only unalerted entries for the
// largest eligible new cluster.
func (s *NearDuplicateToolCallSignal) nextUnalertedCluster() (bestIndices []int, bestDistinct int) {
	active := make([]bool, len(s.trippedClusters))
	for start := range s.history {
		if s.history[start].oversized {
			continue
		}
		indices := s.growCluster(start, false)
		if len(indices) < s.Threshold {
			continue
		}
		// Update active latches BEFORE exact-detector deference so an active
		// alerted burst that temporarily transitions into an exact-repeat run
		// stays latched instead of being pruned and re-alerting when one copy
		// ages out of the sliding window.
		s.absorbIntoTripped(indices, active)
	}
	s.pruneInactiveTripped(active)
	return s.findUnalertedCluster()
}

func (s *NearDuplicateToolCallSignal) findUnalertedCluster() (bestIndices []int, bestDistinct int) {
	for start := range s.history {
		if s.history[start].oversized || s.history[start].alerted {
			continue
		}
		indices := s.growCluster(start, true)
		if len(indices) < s.Threshold {
			continue
		}
		distinct := s.countDistinctIndices(indices)
		if s.deferred(indices, distinct) {
			continue
		}
		if len(indices) > len(bestIndices) {
			bestIndices = indices
			bestDistinct = distinct
		}
	}
	return bestIndices, bestDistinct
}

func (s *NearDuplicateToolCallSignal) absorbIntoTripped(indices []int, active []bool) bool {
	tool := s.history[indices[0]].name
	candTargets := clusterTargetIDs(s.history, indices)
	matched := false
	for i := range s.trippedClusters {
		if s.trippedClusters[i].tool != tool {
			continue
		}
		if differsOnTargetIdentity(candTargets, s.trippedClusters[i].targetIDs) {
			continue
		}
		if !clusterOverlapsSeqs(s.history, indices, s.trippedClusters[i].seqs) {
			continue
		}
		active[i] = true
		matched = true
		for _, idx := range indices {
			s.history[idx].alerted = true
			s.trippedClusters[i].seqs[s.history[idx].seq] = struct{}{}
		}
		mergeClusterTargetsIntoLatch(&s.trippedClusters[i], s.history, indices, candTargets)
	}
	return matched
}

// mergeClusterTargetsIntoLatch adopts explicit target-identity keys that were
// absent when tc first alerted once at least two members of the absorbed
// cluster share that key, without overwriting any existing constraint.
func mergeClusterTargetsIntoLatch(tc *trippedNearDupCluster, history []nearDupEntry, indices []int, candTargets map[string]string) {
	if len(candTargets) == 0 {
		return
	}
	for k, v := range candTargets {
		if _, exists := tc.targetIDs[k]; exists {
			continue
		}
		if countKeyInCluster(history, indices, k) < 2 {
			continue
		}
		if tc.targetIDs == nil {
			tc.targetIDs = make(map[string]string, len(candTargets))
		}
		tc.targetIDs[k] = v
	}
}

func countKeyInCluster(history []nearDupEntry, indices []int, key string) int {
	n := 0
	for _, idx := range indices {
		e := history[idx]
		if !e.oversized && e.parsed.isObj {
			if _, ok := e.parsed.targetIDs[key]; ok {
				n++
			}
		}
	}
	return n
}

// clusterTargetIDs collects the explicit target-identity values carried by any
// member of a target-compatible cluster, preferring the longer (more specific)
// value when both a bare relative path and a qualified path appear.
func clusterTargetIDs(history []nearDupEntry, indices []int) map[string]string {
	var ids map[string]string
	for _, idx := range indices {
		e := history[idx]
		if e.oversized || !e.parsed.isObj || len(e.parsed.targetIDs) == 0 {
			continue
		}
		if ids == nil {
			ids = make(map[string]string, len(e.parsed.targetIDs))
		}
		for k, v := range e.parsed.targetIDs {
			if cur, exists := ids[k]; !exists || len(v) > len(cur) {
				ids[k] = v
			}
		}
	}
	return ids
}

func clusterOverlapsSeqs(history []nearDupEntry, indices []int, seqs map[uint64]struct{}) bool {
	for _, idx := range indices {
		if _, ok := seqs[history[idx].seq]; ok {
			return true
		}
	}
	return false
}

func (s *NearDuplicateToolCallSignal) pruneInactiveTripped(active []bool) {
	if len(s.trippedClusters) == 0 {
		return
	}
	inWindow := make(map[uint64]struct{}, len(s.history))
	for _, e := range s.history {
		inWindow[e.seq] = struct{}{}
	}
	kept := s.trippedClusters[:0]
	for i, tc := range s.trippedClusters {
		if !active[i] {
			continue
		}
		for seq := range tc.seqs {
			if _, ok := inWindow[seq]; !ok {
				delete(tc.seqs, seq)
			}
		}
		if len(tc.seqs) > 0 {
			kept = append(kept, tc)
		}
	}
	s.trippedClusters = kept
}

func (s *NearDuplicateToolCallSignal) growCluster(start int, skipAlerted bool) []int {
	n := len(s.history)
	inCluster := make([]bool, n)
	inCluster[start] = true
	members := make([]int, 0, n)
	members = append(members, start)
	for head := 0; head < len(members); head++ {
		cur := members[head]
		for next := 0; next < n; next++ {
			if inCluster[next] || !s.simAdj[cur][next] {
				continue
			}
			if skipAlerted && s.history[next].alerted {
				continue
			}
			if !s.compatibleWithMembers(members, next) {
				continue
			}
			inCluster[next] = true
			members = append(members, next)
		}
	}
	sort.Ints(members)
	return members
}

func (s *NearDuplicateToolCallSignal) compatibleWithMembers(members []int, cand int) bool {
	for _, m := range members {
		if !s.compat[m][cand] {
			return false
		}
	}
	return true
}

func (s *NearDuplicateToolCallSignal) countDistinctIndices(indices []int) int {
	reps := make([]int, 0, len(indices))
	for _, idx := range indices {
		matched := false
		for _, r := range reps {
			if s.equiv[r][idx] {
				matched = true
				break
			}
		}
		if !matched {
			reps = append(reps, idx)
		}
	}
	return len(reps)
}

// deferred reports whether an exact-match detector already owns this candidate
// cluster (scoped strictly to indices so an exact repeat on one target never
// suppresses a distinct varied cluster on the same tool in a wide window).
func (s *NearDuplicateToolCallSignal) deferred(indices []int, distinct int) bool {
	// When DominantToolCallSignal is wired (DeferDominant > 0), pure exact
	// clusters (distinct < 2) belong to the exact detectors at their tuned
	// thresholds (5 consecutive / 3-lap cycle / 8-of-12 dominant) rather than
	// raising an early near-duplicate Warn at 7 right before dominant halts
	// at 8. When DeferDominant == 0, only concrete run/cycle ownership defers.
	if s.DeferDominant > 0 && distinct < 2 {
		return true
	}
	if s.DeferRun > 0 && s.longestExactRunIn(indices) >= s.DeferRun {
		return true
	}
	if s.DeferDominant > 0 && s.maxExactCountIn(indices) >= s.DeferDominant {
		return true
	}
	if s.DeferCyclePeriod >= 2 && s.hasExactCycleTailFor(indices) {
		return true
	}
	return false
}

func (s *NearDuplicateToolCallSignal) hasExactCycleTailFor(indices []int) bool {
	n := len(s.history)
	for p := 2; p <= s.DeferCyclePeriod; p++ {
		need := p * DefaultCycleRepeats
		if n < need {
			continue
		}
		tailStart := n - need
		if !indicesOverlapRange(indices, tailStart, n) {
			continue
		}
		if cycleTailContiguousAndRepeating(s.history[tailStart:], p) {
			return true
		}
	}
	return false
}

func indicesOverlapRange(indices []int, lo, hi int) bool {
	for _, idx := range indices {
		if idx >= lo && idx < hi {
			return true
		}
	}
	return false
}

func cycleTailContiguousAndRepeating(tail []nearDupEntry, period int) bool {
	keys := make([]string, len(tail))
	for i, c := range tail {
		if i > 0 && c.runBreakBefore {
			return false
		}
		keys[i] = c.key
	}
	return blockRepeats(keys, period) && !uniform(keys[:period])
}

// longestExactRunIn computes the longest contiguous run of exact-equivalent
// calls inside sorted cluster indices, respecting runBreakBefore boundaries
// recorded for exempt tools like wait_and_verify.
func (s *NearDuplicateToolCallSignal) longestExactRunIn(indices []int) int {
	best, run := 0, 0
	for k, idx := range indices {
		if k > 0 && idx == indices[k-1]+1 && !s.history[idx].runBreakBefore && s.equiv[indices[k-1]][idx] {
			run++
		} else {
			run = 1
		}
		if run > best {
			best = run
		}
	}
	return best
}

func (s *NearDuplicateToolCallSignal) maxExactCountIn(indices []int) int {
	counts := make(map[string]int, len(indices))
	best := 0
	for _, idx := range indices {
		k := s.history[idx].key
		counts[k]++
		if counts[k] > best {
			best = counts[k]
		}
	}
	return best
}

// parseNearDupArgs parses a JSON object once into canonical exact-match maps,
// flattened key/value pairs, target-identity keys, and token sets, or
// tokenizes raw non-object args.
func parseNearDupArgs(args string) parsedNearDupArgs {
	if args == "" {
		return parsedNearDupArgs{}
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(args), &m); err != nil || m == nil {
		return parsedNearDupArgs{
			canon:     args,
			rawTokens: tokenizeNearDup(args),
		}
	}
	topExact, topPaths, canon := buildTopLevelExactMaps(m, args)
	flat := make(map[string]string, len(m))
	flattenNearDupMap("", m, flat)
	tokens := make(map[string]map[string]struct{}, len(flat))
	targetIDs := make(map[string]string)
	hasPrimaryQuery := false
	for k, v := range flat {
		tokens[k] = tokenizeNearDup(v)
		if v == "" {
			continue
		}
		leaf := leafKey(k)
		if isPrimaryQueryKey(leaf) {
			hasPrimaryQuery = true
		}
		switch {
		case isURLIdentityKey(leaf):
			targetIDs[k] = baseURLWithoutQuery(v)
		case isTargetIdentityKey(leaf):
			targetIDs[k] = v
		}
	}
	return parsedNearDupArgs{
		canon:           canon,
		isObj:           true,
		hasPrimaryQuery: hasPrimaryQuery,
		topExact:        topExact,
		topPaths:        topPaths,
		flat:            flat,
		tokens:          tokens,
		targetIDs:       targetIDs,
	}
}

func buildTopLevelExactMaps(m map[string]any, fallback string) (topExact, topPaths map[string]string, canon string) {
	cleaned := make(map[string]any, len(m))
	topExact = make(map[string]string, len(m))
	topPaths = make(map[string]string)
	for k, v := range m {
		if s, ok := v.(string); ok && pathishKey(k) {
			c := path.Clean(s)
			cleaned[k] = c
			topPaths[k] = c
			continue
		}
		cleaned[k] = v
		if b, err := json.Marshal(v); err == nil {
			topExact[k] = string(b)
		} else {
			topExact[k] = fmt.Sprint(v)
		}
	}
	if b, err := json.Marshal(cleaned); err == nil {
		canon = string(b)
	} else {
		canon = fallback
	}
	return topExact, topPaths, canon
}

// parsedArgsEquivalent mirrors canonical.go's argsEquivalent using the
// pre-parsed maps without re-invoking json.Unmarshal or json.Marshal.
func parsedArgsEquivalent(a, b parsedNearDupArgs) bool {
	if a.canon == b.canon {
		return true
	}
	if !a.isObj || !b.isObj {
		return false
	}
	if len(a.topExact) != len(b.topExact) || len(a.topPaths) != len(b.topPaths) {
		return false
	}
	for k, va := range a.topExact {
		if vb, ok := b.topExact[k]; !ok || va != vb {
			return false
		}
	}
	for k, va := range a.topPaths {
		vb, ok := b.topPaths[k]
		if !ok || !pathSuffixEquivalent(va, vb) {
			return false
		}
	}
	return true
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

// nearDupSimilarityParsed computes a structural + token similarity score in
// [0, 1] between two pre-parsed calls to the same tool.
func nearDupSimilarityParsed(a, b parsedNearDupArgs) float64 {
	if parsedArgsEquivalent(a, b) {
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
	if differsOnTargetIdentity(a.targetIDs, b.targetIDs) {
		return 0
	}
	if differsOnPrimaryQuery(a, b) {
		return 0
	}

	hasQuery := a.hasPrimaryQuery && b.hasPrimaryQuery
	var matched, total float64
	for k, va := range a.flat {
		w := nearDupKeyWeight(k, hasQuery)
		total += w
		vb, ok := b.flat[k]
		if !ok {
			continue
		}
		matched += w * nearDupValueSimilarity(k, va, vb, a.tokens[k], b.tokens[k])
	}
	for k := range b.flat {
		if _, ok := a.flat[k]; !ok {
			total += nearDupKeyWeight(k, hasQuery)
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

// differsOnTargetIdentity reports whether two pre-extracted target-identity
// maps specify different non-empty values for any shared identifying key.
func differsOnTargetIdentity(ta, tb map[string]string) bool {
	if len(ta) == 0 || len(tb) == 0 {
		return false
	}
	for k, va := range ta {
		vb, ok := tb[k]
		if !ok {
			continue
		}
		leaf := leafKey(k)
		if !isURLIdentityKey(leaf) && pathishKey(leaf) {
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

// primaryQueryMinSimilarity is the minimum identifier-token Jaccard required
// when two calls specify different non-empty values for a primary search key
// (pattern, query, regex, search, q). Set above 0.80 so structured symbol
// sweeps in a shared directory (e.g. "type Foo struct" vs "type Bar struct"
// = 0.50, or "type Foo struct" vs "type FooHandler struct" = 0.75) stay
// silent while casing/separator rewrites (= 1.0) and long multi-clause query
// tweaks (>= 0.85) still match.
const primaryQueryMinSimilarity = 0.85

func isPrimaryQueryKey(leaf string) bool {
	switch leaf {
	case "pattern", "query", "regex", "search", "q":
		return true
	}
	return false
}

func differsOnPrimaryQuery(a, b parsedNearDupArgs) bool {
	for k, va := range a.flat {
		if va == "" || !isPrimaryQueryKey(leafKey(k)) {
			continue
		}
		vb, ok := b.flat[k]
		if !ok || vb == "" || va == vb {
			continue
		}
		ta, tb := a.tokens[k], b.tokens[k]
		if len(ta) == 0 || len(tb) == 0 || tokenJaccard(ta, tb) < primaryQueryMinSimilarity {
			return true
		}
	}
	return false
}

func isNonTargetModifierKey(leaf string) bool {
	switch leaf {
	case "file_type", "filetype", "direction", "sort_direction", "order_direction", "profile":
		return true
	}
	return false
}

func isTargetIdentityKey(leaf string) bool {
	if isNonTargetModifierKey(leaf) {
		return false
	}
	if pathishKey(leaf) {
		return true
	}
	switch leaf {
	case "root", "repo", "repository", "branch", "source_branch", "target_branch",
		"host", "bucket", "table", "peer",
		"name", "resource_name", "pod", "pod_name", "container",
		"deployment", "service", "node", "id", "resource_id",
		"session_id", "kind", "resource_type", "namespace",
		"cluster", "cluster_name", "project", "project_id",
		"agent", "location", "region", "zone":
		return true
	}
	return false
}

// nearDupKeyWeight returns the similarity weight for a flattened argument key.
// Pagination, windowing, and formatting modifiers carry 0.25 so tweaking
// limit/page_token/since/tail/glob/context_lines on the same target still
// scores high; query-filter keys carry 0.50 so dropping or broadening a filter
// is caught; primary search/query keys (pattern, query, regex, search, q)
// carry 2.0 (and pagination offset alongside a shared primary query carries
// 0.25) so tweaking secondary filters or result offsets around the same query
// still warns; other substantive keys (including file-slice
// offset/start_line/end_line when reading files, command, and edit contents)
// carry 1.0 so legitimate file pagination and distinct edits stay below
// threshold.
func nearDupKeyWeight(k string, hasQuery bool) float64 {
	leaf := leafKey(k)
	if isPrimaryQueryKey(leaf) {
		return 2.0
	}
	if hasQuery && leaf == "offset" {
		return 0.25
	}
	switch leaf {
	case "limit", "page", "page_size", "pagesize", "page_token", "pagetoken",
		"cursor", "next_token", "since", "until", "start_time", "end_time",
		"timeout", "timeout_seconds", "tail", "tail_lines", "max_results",
		"max_items", "format", "output", "sort", "sort_by", "order",
		"verbose", "pretty", "glob", "include", "exclude", "file_type",
		"context", "context_lines", "before", "after", "case_sensitive":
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
