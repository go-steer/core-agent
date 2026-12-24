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
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// readOnlyFileBashVerbs are the built-in BundleReadOnly verbs that inspect
// filesystem paths. Before honoring a built-in read_only allow rule for any
// of these verbs, the gate parses the command with mvdan.cc/sh/v3, extracts
// path candidates conservatively across all arguments (including flag values
// and --opt=val forms), and verifies PathScope.AccessFor and credential-file
// protection (#1749).
var readOnlyFileBashVerbs = setOf(
	"cat", "head", "tail", "grep", "egrep", "fgrep", "rg",
	"sort", "uniq", "cut", "wc", "file", "ls", "tree", "find", "du",
)

// isReadOnlyFileBashRule reports whether a BundleReadOnly policy pattern
// targets one of the file-reading bash verbs that must be path-scoped.
func isReadOnlyFileBashRule(pattern string) bool {
	if !strings.HasPrefix(pattern, "bash:") {
		return false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(pattern, "bash:"))
	if rest == "" {
		return false
	}
	verb := rest
	if i := strings.IndexAny(rest, " \t*"); i >= 0 {
		verb = rest[:i]
	}
	_, ok := readOnlyFileBashVerbs[filepath.Base(verb)]
	return ok
}

// splitBuiltinReadOnlyRules partitions built-in allow patterns into
// path-scoped file-reading bash rules (from BundleReadOnly) and all other
// built-in rules.
func splitBuiltinReadOnlyRules(patterns []string) (normal, pathScoped []string) {
	readOnlySet := setOf(Bundles[BundleReadOnly]...)
	for _, p := range patterns {
		if _, inRO := readOnlySet[p]; inRO && isReadOnlyFileBashRule(p) {
			pathScoped = append(pathScoped, p)
		} else {
			normal = append(normal, p)
		}
	}
	return normal, pathScoped
}

// bashReadCandidate is one argument token (or flag value) extracted from a
// simple literal bash command, tagged with whether any part of the original
// shell word was unquoted (and therefore subject to bash glob, brace, or tilde
// expansion).
type bashReadCandidate struct {
	val               string
	unquoted          bool
	hasEscapableSlash bool // true when `\` appears in unquoted Lit or DblQuoted (not SglQuoted)
}

// bashReadOnlyPathsAllowed parses a simple literal bash command with
// mvdan.cc/sh/v3, checks every non-flag token and --opt=val value against
// glob/brace/~user expansion, credential files, host credential directories,
// and PathScope.AccessFor(AccessRead) (#1749). Checking every positional and
// flag value conservatively avoids GNU/BSD/ripgrep flag-parsing discrepancies:
// harmless in-workspace relative tokens (e.g. "5", "README.md", "'*.go'")
// resolve inside the workspace and pass trivially.
func (g *Gate) bashReadOnlyPathsAllowed(ctx context.Context, command string) bool {
	cands, ok := extractBashReadCandidates(command)
	if !ok {
		return false
	}
	wt := IsolatedWorktreeFromContext(ctx)
	for _, c := range cands {
		if hasUnsafeReadPathToken(c.val, c.unquoted, c.hasEscapableSlash) {
			return false
		}
		target := g.resolveBashPath(ctx, c.val)
		if g.credentialFileDenial("bash", target) != nil {
			return false
		}
		if g.dirContainsProtectedCredentialFile(target) {
			return false
		}
		if g.isProtectedHostCredentialReadPath(target) {
			return false
		}
		if wt != "" {
			if abs, err := ResolvePath(target); err == nil && isInsideWorktree(abs, wt) {
				continue
			}
		}
		if g.scope == nil {
			return false
		}
		access, err := g.scope.AccessFor(target)
		if err != nil || !access.Allows(AccessRead) {
			return false
		}
	}
	return true
}

// hasUnsafeReadPathToken fails closed on unquoted shell glob/brace
// metacharacters (*, ?, [, {, }) that bash expands after the gate runs, on
// backslash escapes outside single quotes (which literalWord preserves
// un-unescaped in unquoted and double-quoted words), and on ~user tilde forms
// that expandUser does not resolve.
func hasUnsafeReadPathToken(raw string, unquoted, hasEscapableSlash bool) bool {
	if hasEscapableSlash && strings.ContainsRune(raw, '\\') {
		return true
	}
	if unquoted && strings.ContainsAny(raw, "*?[{}") {
		return true
	}
	if strings.HasPrefix(raw, "~") && raw != "~" && !strings.HasPrefix(raw, "~/") {
		return true
	}
	return false
}

// dirContainsProtectedCredentialFile reports whether target is a non-workspace
// directory (such as ~/.core-agent) that contains any registered daemon
// credential/state file, preventing recursive read-only bash commands like
// `grep -ra . ~/.core-agent` from auto-allowing.
func (g *Gate) dirContainsProtectedCredentialFile(target string) bool {
	if g == nil || g.creds == nil {
		return false
	}
	resolved, err := ResolvePath(target)
	if err != nil {
		return true // fail closed
	}
	// Do not block ordinary workspace-root commands (`ls -la`, `find .`) when
	// a project happens to place a custom --session-db-path inside the workspace;
	// direct reads of the file itself remain refused by credentialFileDenial.
	// Never exempt $HOME (lexical or symlink-resolved) or "/" even if configured
	// as a project root, because recursive reads from $HOME reach
	// ~/.core-agent/sessions.db* directly.
	isHomeOrRoot := resolved == "/"
	if !isHomeOrRoot {
		if home, _ := os.UserHomeDir(); home != "" {
			for _, hc := range candidatePaths(home) {
				if resolved == hc {
					isHomeOrRoot = true
					break
				}
			}
		}
	}
	if g.scope != nil && !isHomeOrRoot {
		for _, rw := range g.scope.rwRoots {
			if resolved == rw {
				return false
			}
		}
	}
	for _, cf := range g.CredentialFiles() {
		if cf == resolved || isInside(cf, resolved) {
			return true
		}
		if rcf, rerr := ResolvePath(cf); rerr == nil && (rcf == resolved || isInside(rcf, resolved)) {
			return true
		}
	}
	return false
}

// isProtectedHostCredentialReadPath reports whether target resolves to a
// sensitive host credential directory/file (e.g. ~/.aws, ~/.ssh, ~/.kube,
// ~/.gnupg, ~/.config/gcloud, ~/.netrc, ~/.git-credentials, /etc/shadow)
// even when projectRoot is $HOME or "/".
func (g *Gate) isProtectedHostCredentialReadPath(target string) bool {
	return protectedHostCredentialPath(target, g.isProjectRootStrictlyInside)
}

// protectedHostCredentialPath reports whether target resolves to a
// protected host credential directory/file. exempt, when non-nil, lets a
// caller skip a protected path (the gate exempts one that contains a
// configured project root).
func protectedHostCredentialPath(target string, exempt func(prot string) bool) bool {
	candidates := candidatePaths(target)
	home, _ := os.UserHomeDir()
	var homeCandidates []string
	if home != "" {
		homeCandidates = candidatePaths(home)
	}
	hostCredRel := append(slices.Clone(protectedHostCredentialDirs), ".netrc", ".git-credentials")
	for _, cand := range candidates {
		if cand == "/etc/shadow" || strings.HasPrefix(cand, "/etc/shadow.") {
			return true
		}
		for _, hc := range homeCandidates {
			for _, rel := range hostCredRel {
				prot := filepath.Join(hc, rel)
				if (cand == prot || isInside(cand, prot)) && (exempt == nil || !exempt(prot)) {
					return true
				}
			}
		}
	}
	return false
}

// extractBashReadCandidates parses command as a single simple literal bash
// command and returns every non-flag argument and flag value as a path
// candidate. Returns ok=false if command is not a simple literal command.
func extractBashReadCandidates(command string) ([]bashReadCandidate, bool) {
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	file, err := parser.Parse(strings.NewReader(command), "")
	if err != nil || len(file.Stmts) != 1 {
		return nil, false
	}
	stmt := file.Stmts[0]
	if stmt.Background || stmt.Coprocess || stmt.Negated || len(stmt.Redirs) > 0 {
		return nil, false
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 {
		return nil, false
	}
	verb, lit := literalWord(call.Args[0])
	if !lit {
		return nil, false
	}
	base := cleanCommandVerb(verb)
	if _, isReader := readOnlyFileBashVerbs[base]; !isReader {
		return nil, true
	}
	var cands []bashReadCandidate
	afterDash := false
	for _, w := range call.Args[1:] {
		val, ok := literalWord(w)
		if !ok {
			return nil, false
		}
		unquoted := wordHasUnquotedLit(w)
		escapableSlash := wordHasEscapableBackslash(w)
		if !afterDash {
			if val == "--" {
				afterDash = true
				continue
			}
			if strings.HasPrefix(val, "-") && val != "-" {
				// Fail closed on --files0-from / -files0-from (including GNU
				// getopt unambiguous abbreviations like --fi= on sort/wc/du):
				// reading a list of arbitrary paths from a workspace file
				// bypasses static path checks.
				if strings.HasPrefix(val, "--fi") || strings.HasPrefix(val, "-files0") ||
					((base == "wc" || base == "du" || base == "sort") && strings.HasPrefix(val, "--f")) {
					return nil, false
				}
				// Extract value from --opt=VAL (including GNU abbreviations).
				if eq := strings.IndexByte(val, '='); eq >= 0 && eq+1 < len(val) {
					cands = append(cands, bashReadCandidate{val: val[eq+1:], unquoted: unquoted, hasEscapableSlash: escapableSlash})
				} else if !strings.HasPrefix(val, "--") && len(val) > 2 {
					// Short flag cluster with possible attached path/filename/glob
					// (e.g. -fcred-link, -ifcred-link, -bf/etc/shadow, -bf../secret):
					// check every suffix starting after a leading flag letter so
					// neither bare filenames nor clustered flags can smuggle a
					// symlink, credential file, or out-of-scope path.
					for i := 2; i < len(val); i++ {
						cands = append(cands, bashReadCandidate{val: val[i:], unquoted: unquoted, hasEscapableSlash: escapableSlash})
						if val[i] == '/' || val[i] == '~' || val[i] == '.' {
							break
						}
					}
				}
				continue
			}
		}
		if val == "-" {
			continue
		}
		cands = append(cands, bashReadCandidate{val: val, unquoted: unquoted, hasEscapableSlash: escapableSlash})
	}
	// Always check "." for directory-defaulting verbs (ls, tree, du, find):
	// in a normal workspace "." passes trivially, and when projectRoot is
	// $HOME or "/" it ensures `find -maxdepth 3` / `tree -L 2` / `ls -la`
	// still hit dirContainsProtectedCredentialFile.
	if base == "ls" || base == "tree" || base == "du" || base == "find" {
		cands = append(cands, bashReadCandidate{val: ".", unquoted: false})
	}
	return cands, true
}

// wordHasEscapableBackslash reports whether w contains a backslash inside an
// unquoted *syntax.Lit or *syntax.DblQuoted part (where bash processes escapes,
// unlike *syntax.SglQuoted where backslashes are literal).
func wordHasEscapableBackslash(w *syntax.Word) bool {
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			if strings.ContainsRune(p.Value, '\\') {
				return true
			}
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				if lit, ok := inner.(*syntax.Lit); ok && strings.ContainsRune(lit.Value, '\\') {
					return true
				}
			}
		}
	}
	return false
}

// wordHasUnquotedLit reports whether w contains any unquoted *syntax.Lit part.
func wordHasUnquotedLit(w *syntax.Word) bool {
	for _, part := range w.Parts {
		if _, isLit := part.(*syntax.Lit); isLit {
			return true
		}
	}
	return false
}

// resolveBashPath expands a leading tilde and resolves relative paths against
// the gate's effective working directory (ctx WorkDir, falling back to the
// first configured project root).
func (g *Gate) resolveBashPath(ctx context.Context, raw string) string {
	expanded := expandUser(strings.TrimSpace(raw))
	if expanded == "" || filepath.IsAbs(expanded) {
		return expanded
	}
	if wd := g.effectiveWorkDir(ctx); wd != "" {
		return filepath.Join(wd, expanded)
	}
	return expanded
}

// findBashControlPlaneTargets parses command with mvdan.cc/sh/v3, extracts
// redirection and mutating-verb argument targets (including directory-target
// joins for cp/mv/ln/install and additive `cd` directory tracking), resolves
// each path (including tilde/$HOME expansion and symlinks), and returns all
// unique resolved paths matching isControlPlanePath or isApproverInstructions
// (#1749).
//
// Defense-in-depth: AST target extraction catches direct shell writes,
// redirections, common mutating verbs (tee, cp, mv, rm, sed -i, dd), and
// sh -c wrappers across all permission modes (including yolo and matching
// allow grants). It is NOT a complete security boundary against shell
// variable/glob indirection, pushd, or arbitrary interpreters (e.g.
// `python3 -c`), which require OS sandboxing.
func (g *Gate) findBashControlPlaneTargets(ctx context.Context, command string) []string {
	var hits []string
	seen := make(map[string]struct{})
	for _, raw := range extractBashControlPlaneTargets(ctx, g, command) {
		norm := normalizeShellPathToken(raw)
		if norm == "" {
			continue
		}
		abs := g.resolveBashPath(ctx, norm)
		resolved, err := ResolvePath(abs)
		if err != nil {
			resolved = filepath.Clean(abs)
		}
		if isControlPlanePath(resolved) || g.isApproverInstructions(resolved) {
			if _, dup := seen[resolved]; !dup {
				seen[resolved] = struct{}{}
				hits = append(hits, resolved)
			}
		}
	}
	return hits
}

func (g *Gate) findBashControlPlaneTarget(ctx context.Context, command string) string {
	hits := g.findBashControlPlaneTargets(ctx, command)
	if len(hits) == 0 {
		return ""
	}
	return hits[0]
}

// extractBashControlPlaneTargets walks the mvdan.cc/sh/v3 AST for command
// (recursing into sh -c / bash -c wrappers up to a bounded depth) and returns
// all redirection targets and mutating-verb file operands.
func extractBashControlPlaneTargets(ctx context.Context, g *Gate, command string) []string {
	var targets []string
	dirs := []string{""}
	collectBashControlPlaneTargets(ctx, g, command, 0, &dirs, &targets)
	return targets
}

func collectBashControlPlaneTargets(ctx context.Context, g *Gate, command string, depth int, dirs *[]string, targets *[]string) {
	if depth > 4 {
		return
	}
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	file, err := parser.Parse(strings.NewReader(command), "")
	if err != nil {
		*targets = append(*targets, extractBashWriteTargets(command)...)
		return
	}
	syntax.Walk(file, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Stmt:
			for _, r := range n.Redirs {
				if isWriteRedirect(r) {
					if w := denylistWordString(r.Word); w != "" {
						appendTargetsAcrossDirs(*dirs, []string{w}, targets)
					}
				}
			}
		case *syntax.CallExpr:
			collectCallControlPlaneTargets(ctx, g, n, depth, dirs, targets)
		}
		return true
	})
}

func appendTargetsAcrossDirs(dirs, rawTargets []string, targets *[]string) {
	for _, raw := range rawTargets {
		if raw == "" {
			continue
		}
		if filepath.IsAbs(raw) || strings.HasPrefix(raw, "~") || strings.HasPrefix(raw, "$") {
			*targets = append(*targets, raw)
			continue
		}
		for _, d := range dirs {
			if d == "" {
				*targets = append(*targets, raw)
			} else {
				*targets = append(*targets, filepath.Join(d, raw))
			}
		}
	}
}

func isWriteRedirect(r *syntax.Redirect) bool {
	if r == nil || r.Word == nil {
		return false
	}
	switch r.Op {
	case syntax.RdrOut, syntax.AppOut, syntax.RdrAll, syntax.AppAll, syntax.RdrClob, syntax.RdrInOut:
		return true
	case syntax.DplOut:
		// In bash, `>&file` redirects stdout+stderr to `file` when the word
		// is neither `-` nor an integer file descriptor (e.g. `2>&1`).
		w := denylistWordString(r.Word)
		if w == "" || w == "-" || isAllDigits(w) {
			return false
		}
		return true
	}
	return false
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func collectCallControlPlaneTargets(ctx context.Context, g *Gate, call *syntax.CallExpr, depth int, dirs *[]string, targets *[]string) {
	if len(call.Args) == 0 {
		return
	}
	tokens := make([]string, 0, len(call.Args))
	for _, w := range call.Args {
		tokens = append(tokens, denylistWordString(w))
	}
	tokens = unwrapCommandTokens(tokens)
	if len(tokens) == 0 {
		return
	}
	if inner, ok := extractShellDashCScript(tokens); ok {
		collectBashControlPlaneTargets(ctx, g, inner, depth+1, dirs, targets)
		return
	}
	verb := cleanCommandVerb(tokens[0])
	args := tokens[1:]
	if verb == "cd" {
		for _, a := range args {
			if a == "--" || strings.HasPrefix(a, "-") {
				continue
			}
			// Keep original workdir "" AND every cd target seen so a failing
			// or subshell-scoped `cd /nonexistent` can never mask a real write.
			last := (*dirs)[len(*dirs)-1]
			next := a
			if last != "" && !filepath.IsAbs(a) && !strings.HasPrefix(a, "~") && !strings.HasPrefix(a, "$") {
				next = filepath.Join(last, a)
			}
			if !slices.Contains(*dirs, next) {
				*dirs = append(*dirs, next)
			}
			if !slices.Contains(*dirs, a) {
				*dirs = append(*dirs, a)
			}
			return
		}
		return
	}
	var rawTargets []string
	if verb == "dd" {
		for _, a := range args {
			if strings.HasPrefix(a, "of=") {
				rawTargets = append(rawTargets, strings.TrimPrefix(a, "of="))
			}
		}
	} else if verb == "sed" {
		TargetsFromSed(args, &rawTargets)
	} else if _, ok := bashMutatingVerbs[verb]; ok {
		rawTargets = append(rawTargets, positionalMutatingTargets(verb, args)...)
		rawTargets = append(rawTargets, dirDestinationCopyTargets(ctx, g, verb, args)...)
	}
	appendTargetsAcrossDirs(*dirs, rawTargets, targets)
}

// dirDestinationCopyTargets synthesizes <dest>/<base(src)> targets for
// cp/mv/ln/install when dest is a directory (trailing slash, ".", "..", -t,
// multiple sources, or an existing directory on disk) so `cp /tmp/config.json .agents/`
// and `mv /tmp/AGENTS.md .` are checked without falsely flagging
// `cp AGENTS.md /tmp/backup.md`.
func dirDestinationCopyTargets(ctx context.Context, g *Gate, verb string, args []string) []string {
	if verb != "cp" && verb != "mv" && verb != "ln" && verb != "install" {
		return nil
	}
	var pos []string
	var targetDir string
	afterDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !afterDash {
			if a == "--" {
				afterDash = true
				continue
			}
			if a == "-t" || a == "--target-directory" {
				if i+1 < len(args) {
					targetDir = args[i+1]
					i++
				}
				continue
			}
			if strings.HasPrefix(a, "--target-directory=") {
				targetDir = strings.TrimPrefix(a, "--target-directory=")
				continue
			}
			if strings.HasPrefix(a, "-t") && len(a) > 2 {
				targetDir = a[2:]
				continue
			}
			if strings.HasPrefix(a, "-") {
				continue
			}
		}
		pos = append(pos, a)
	}
	var sources []string
	dest := targetDir
	if dest != "" {
		sources = pos
	} else if len(pos) >= 2 {
		sources = pos[:len(pos)-1]
		dest = pos[len(pos)-1]
	}
	if dest == "" || len(sources) == 0 {
		return nil
	}
	isDirDest := targetDir != "" || len(sources) > 1 ||
		strings.HasSuffix(dest, "/") || dest == "." || dest == ".."
	if !isDirDest && g != nil {
		if info, err := os.Stat(g.resolveBashPath(ctx, dest)); err == nil && info.IsDir() {
			isDirDest = true
		}
	}
	if !isDirDest {
		return nil
	}
	out := make([]string, 0, len(sources))
	for _, src := range sources {
		base := filepath.Base(src)
		if base != "" && base != "." && base != "/" {
			out = append(out, filepath.Join(dest, base))
		}
	}
	return out
}
