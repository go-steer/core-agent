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

package permissions

import (
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// Policy interprets the allow/deny pattern lists from
// .agents/config.json's `permissions` block.
//
// Pattern grammar:
//
//	<tool>:<glob>     — applies only when the request is for <tool>
//	<glob>            — applies to any tool (matched against request key)
//
// `<glob>` is matched with path/filepath.Match, so it understands `*`,
// `?`, and character classes. The "key" of a request depends on the
// tool: for bash it is the command string, for file tools it is the
// resolved absolute path. Wildcards work the same for both.
//
// The mutex guards live policy extension via AddAllow/AddDeny so the
// TUI's /allow and /deny slash commands can patch the policy from one
// goroutine while Match is consulting it from another (typically the
// agent's tool-call goroutine).
type Policy struct {
	mu    sync.RWMutex
	allow []rule
	deny  []rule
}

type rule struct {
	tool       string // empty = applies to all tools
	pat        string // glob pattern
	pathScoped bool   // true for built-in BundleReadOnly file-reading bash rules (#1749)
}

// NewPolicy parses the configured allow/deny patterns. Bad patterns
// fail fast so misconfigurations surface at startup, not when the
// agent first triggers a tool.
func NewPolicy(allow, deny []string) (*Policy, error) {
	a, err := parseRules(allow)
	if err != nil {
		return nil, err
	}
	d, err := parseRules(deny)
	if err != nil {
		return nil, err
	}
	return &Policy{allow: a, deny: d}, nil
}

func parseRules(patterns []string) ([]rule, error) {
	out := make([]rule, 0, len(patterns))
	for _, p := range patterns {
		r := rule{}
		if i := strings.Index(p, ":"); i >= 0 {
			r.tool = p[:i]
			r.pat = p[i+1:]
		} else {
			r.pat = p
		}
		if _, err := filepath.Match(r.pat, ""); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// Outcome is the result of consulting the policy. It is used by the
// gate to decide what to do next; it is not the final say (the gate
// also consults the bash denylist, the path scope, and the mode).
type Outcome int

const (
	OutcomeUnmatched Outcome = iota // no allow/deny rule matched
	OutcomeAllow
	OutcomeDeny
)

// Match returns OutcomeDeny if any deny rule matches the request,
// OutcomeAllow if any allow rule matches and no deny rule matches,
// otherwise OutcomeUnmatched. Deny always wins.
//
// Allow-side matching for bash is stricter than deny-side matching:
// a trailing-`*` prefix rule (the matchGlob open-prefix path, e.g.
// "bash:cat *") only auto-allows a command that safecmd classifies
// as a single simple literal command that clears its verb profile —
// otherwise `cat f; rm -rf ~` would ride an allowlist entry meant
// for plain file reads. Deny rules stay maximally broad on purpose:
// weakening a deny would be a security regression.
func (p *Policy) Match(tool, key string) Outcome {
	return p.matchInDir(tool, key, "")
}

func newPolicyWithPathScoped(allow, pathScopedAllow, deny []string) (*Policy, error) {
	psa, err := parseRules(pathScopedAllow)
	if err != nil {
		return nil, err
	}
	for i := range psa {
		psa[i].pathScoped = true
	}
	a, err := parseRules(allow)
	if err != nil {
		return nil, err
	}
	d, err := parseRules(deny)
	if err != nil {
		return nil, err
	}
	combined := make([]rule, 0, len(psa)+len(a))
	combined = append(combined, psa...)
	combined = append(combined, a...)
	return &Policy{allow: combined, deny: d}, nil
}

func (p *Policy) matchInDir(tool, key, baseDir string) Outcome {
	return p.matchInDirWithPathCheck(tool, key, baseDir, nil)
}

func (p *Policy) matchInDirWithPathCheck(tool, key, baseDir string, pathAllowed func(string) bool) Outcome {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if matchAny(p.deny, tool, key) {
		return OutcomeDeny
	}
	if matchAnyAllowInDir(p.allow, tool, key, baseDir, pathAllowed) {
		return OutcomeAllow
	}
	return OutcomeUnmatched
}

// AddAllow validates and appends patterns to the allow set. Existing
// patterns are skipped (idempotent — the /allow slash command can be
// retried without growing the policy). Bad patterns abort the whole
// call without partial mutation so the on-disk config and the live
// policy stay in sync after a failed parse.
func (p *Policy) AddAllow(patterns []string) error {
	added, err := parseRules(patterns)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range added {
		if containsRule(p.allow, r) {
			continue
		}
		p.allow = append(p.allow, r)
	}
	return nil
}

// AddDeny is the symmetric extension for deny rules. Deny always
// wins in Match, so adding a deny pattern mid-session can override a
// previously-allowed rule without restart.
func (p *Policy) AddDeny(patterns []string) error {
	added, err := parseRules(patterns)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range added {
		if containsRule(p.deny, r) {
			continue
		}
		p.deny = append(p.deny, r)
	}
	return nil
}

func containsRule(rs []rule, r rule) bool {
	for _, existing := range rs {
		if existing.tool == r.tool && existing.pat == r.pat && existing.pathScoped == r.pathScoped {
			return true
		}
	}
	return false
}

// RawPatterns returns the original "tool:pattern" strings the Policy
// was built from, as two slices (allow, deny). The patterns are
// reconstituted (tool prefix re-added when present) so the output
// round-trips with the JSON config form. Used by Gate.Snapshot() to
// surface configured policy without leaking the parsed rule struct.
func (p *Policy) RawPatterns() (allow, deny []string) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return formatRules(p.allow), formatRules(p.deny)
}

func formatRules(rs []rule) []string {
	if len(rs) == 0 {
		return nil
	}
	out := make([]string, len(rs))
	for i, r := range rs {
		if r.tool == "" {
			out[i] = r.pat
		} else {
			out[i] = r.tool + ":" + r.pat
		}
	}
	return out
}

// allowRules / denyRules give package-internal access to the parsed
// rule slices so the gate can compute pre-flight tool-state without
// the public Match() shape (which requires a candidate key).
//
// Both return a copy taken under the read lock: AddAllow / AddDeny
// append under the write lock, and a caller ranging over the live
// slice would race them.
func (p *Policy) allowRules() []rule {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return slices.Clone(p.allow)
}

func (p *Policy) denyRules() []rule {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return slices.Clone(p.deny)
}

func matchAny(rules []rule, tool, key string) bool {
	for _, r := range rules {
		if r.tool != "" && r.tool != tool {
			continue
		}
		if matchGlob(r.pat, key) {
			return true
		}
	}
	return false
}

// matchAnyAllow is matchAny with the bash auto-allow guard: an
// open-prefix pattern ("<literal prefix>*") matching a bash request
// only counts when the command passes the safecmd analysis (single
// simple command, literal argv, verb profile clear). Exact-match
// rules are unchanged — an operator who allowlists a literal command
// string gets exactly that string, chaining metacharacters included.
//
// The safecmd result is computed at most once per Match call and only
// when an open-prefix bash rule actually matches, so the parser cost
// is not paid on the hot path for non-bash tools.
func matchAnyAllowInDir(rules []rule, tool, key, baseDir string, pathAllowed func(string) bool) bool {
	safeComputed, safe := false, false
	pathComputed, pathOK := false, false
	for _, r := range rules {
		if r.tool != "" && r.tool != tool {
			continue
		}
		if r.pat == key && !hasGlobEscape(r.pat) {
			if !r.pathScoped || pathAllowed == nil {
				return true // exact match: unchanged semantics
			}
			if !pathComputed {
				pathOK = pathAllowed(key)
				pathComputed = true
			}
			if pathOK {
				return true
			}
			continue
		}
		if !globMatchAllow(r.pat, key, baseDir, tool == "bash") {
			continue
		}
		if tool == "bash" && hasUnescapedGlob(r.pat) {
			if !safeComputed {
				safe = bashSafeForAutoAllow(key)
				safeComputed = true
			}
			if !safe {
				// Unsafe command matched a wildcard bash rule: keep scanning —
				// a later exact rule may still legitimately match.
				continue
			}
		}
		if r.pathScoped && pathAllowed != nil {
			if !pathComputed {
				pathOK = pathAllowed(key)
				pathComputed = true
			}
			if !pathOK {
				// Out-of-scope or credential path matched a path-scoped built-in
				// read_only rule: keep scanning in case an explicit operator rule
				// allows it.
				continue
			}
		}
		return true
	}
	return false
}

// hasUnescapedGlob reports whether pattern contains any unescaped glob
// metacharacter (*, ?, or [). Escaped literals produced by escapeGlob
// return false so operator "allow always" grants for an exact command
// keep matching only that exact command (#1179, #1749).
func hasUnescapedGlob(pattern string) bool {
	for i := 0; i < len(pattern); i++ {
		if pattern[i] == '\\' && i+1 < len(pattern) {
			i++
			continue
		}
		switch pattern[i] {
		case '*', '?', '[':
			return true
		}
	}
	return false
}

// isOpenPrefixPattern reports whether pattern uses the trailing-`*`
// open-prefix form matchGlob special-cases (a literal prefix followed
// by a single trailing `*`).
func isOpenPrefixPattern(pattern string) bool {
	if !strings.HasSuffix(pattern, "*") || strings.ContainsAny(pattern[:len(pattern)-1], "*?[") {
		return false
	}
	// A `*` behind an odd run of backslashes is escaped: a literal
	// star, not an open prefix (#1179). Without this, escapeGlob's
	// `rm \*` would still read as "anything starting with `rm \`".
	escapes := 0
	for i := len(pattern) - 2; i >= 0 && pattern[i] == '\\'; i-- {
		escapes++
	}
	return escapes%2 == 0
}

// hasGlobEscape reports whether pattern contains one of the escapes
// escapeGlob writes. matchAnyAllow skips its exact-string shortcut for
// such a pattern (#1179): the always-grant `echo x\\; rm -rf ~` is for
// the call `echo x\; rm -rf ~`, and comparing it to a key as a plain
// string would also allow the different call spelled like the pattern.
// Every pattern escapeGlob changed contains one; a hand-written allow
// with some other backslash, `echo a\b`, keeps the shortcut it had.
func hasGlobEscape(pattern string) bool {
	return strings.Contains(pattern, `\*`) || strings.Contains(pattern, `\?`) ||
		strings.Contains(pattern, `\[`) || strings.Contains(pattern, `\\`)
}

// escapeGlob backslash-escapes the characters matchGlob treats as glob
// syntax, so the result matches s and nothing else. The gate runs a
// prompt's PersistKey through it before installing an "allow always"
// pattern (#1179): the key is a command or call the operator saw and
// approved, and a `*`, `?` or `[` inside it must not turn one approved
// call into a wildcard over others — nor an unbalanced `[` into an
// install error. It relies on filepath.Match's escape syntax, which
// Windows does not have; no release targets Windows.
func escapeGlob(s string) string {
	if !strings.ContainsAny(s, `*?[\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	// Byte-wise: the four are ASCII, and ranging over runes would
	// turn invalid UTF-8 into U+FFFD and a pattern its own key misses.
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '*', '?', '[', '\\':
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// matchGlob tries an exact match first (so the pattern "git status" only
// matches the literal command, not "git statusabc"), then a path-style
// glob via filepath.Match. A trailing `*` is treated as an open prefix
// match too, which is friendlier for command patterns like "git diff*".
func matchGlob(pattern, s string) bool {
	return pattern == s || globMatch(pattern, s)
}

// globMatch is matchGlob without the exact-string shortcut.
func globMatch(pattern, s string) bool {
	if isOpenPrefixPattern(pattern) {
		return strings.HasPrefix(s, pattern[:len(pattern)-1])
	}
	if ok, _ := filepath.Match(pattern, s); ok {
		return true
	}
	return false
}

// globMatchAllow is globMatch for allow and auto-eligible rules (#1274).
// When an open-prefix pattern ends in a path prefix (containing '/'),
// the matched path token must stay inside that prefix both after
// lexical cleaning (path.Clean, with no ".." segments) and after
// symlink resolution (ResolvePath).
func globMatchAllow(pattern, s, baseDir string, isBash bool) bool {
	if isOpenPrefixPattern(pattern) {
		return allowOpenPrefixMatches(pattern[:len(pattern)-1], s, baseDir, isBash)
	}
	if ok, _ := filepath.Match(pattern, s); ok {
		return true
	}
	return false
}

func allowOpenPrefixMatches(prefix, s, baseDir string, isBash bool) bool {
	if !strings.HasPrefix(s, prefix) {
		return false
	}
	lastSpace := -1
	if isBash {
		lastSpace = strings.LastIndexAny(prefix, " \t")
	}
	pathPrefix := prefix[lastSpace+1:]
	if !strings.Contains(pathPrefix, "/") {
		return true
	}
	candToken := s[lastSpace+1:]
	if isBash {
		if sp := strings.IndexAny(candToken, " \t"); sp >= 0 {
			candToken = candToken[:sp]
		}
	}
	if strings.ContainsAny(candToken, "'\"\\") || slices.Contains(strings.Split(candToken, "/"), "..") {
		return false
	}
	return lexicalAndResolvedPathStayInside(pathPrefix, candToken, baseDir)
}

func lexicalAndResolvedPathStayInside(pathPrefix, candToken, baseDir string) bool {
	cleanPrefix := path.Clean(pathPrefix)
	cleanCand := path.Clean(candToken)
	rootDir := cleanPrefix
	if strings.HasSuffix(pathPrefix, "/") {
		if cleanPrefix == "/" {
			if !strings.HasPrefix(cleanCand, "/") {
				return false
			}
		} else if cleanPrefix != "." && cleanCand != cleanPrefix && !strings.HasPrefix(cleanCand, cleanPrefix+"/") {
			return false
		}
	} else {
		if !strings.HasPrefix(cleanCand, cleanPrefix) {
			return false
		}
		rootDir = path.Dir(cleanPrefix)
		if rootDir != "." && cleanCand != rootDir && !strings.HasPrefix(cleanCand, rootDir+"/") {
			return false
		}
	}
	return resolvedPathStaysInside(rootDir, candToken, baseDir)
}

func resolvedPathStaysInside(rootDir, candToken, baseDir string) bool {
	rootPath := filepath.FromSlash(rootDir)
	candPath := filepath.FromSlash(candToken)
	if baseDir != "" {
		if !filepath.IsAbs(rootPath) {
			rootPath = filepath.Join(baseDir, rootPath)
		}
		if !filepath.IsAbs(candPath) {
			candPath = filepath.Join(baseDir, candPath)
		}
	}
	resolvedRoot, err := ResolvePath(rootPath)
	if err != nil {
		return false
	}
	resolvedCand, err := ResolvePath(candPath)
	if err != nil {
		return false
	}
	return isInside(resolvedCand, resolvedRoot)
}
