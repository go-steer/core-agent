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

// Package permissions implements the central permission gate that
// decides whether each tool invocation may proceed.
//
// The gate consults, in order:
//  1. Bash denylist (built-in patterns; best-effort defense-in-depth,
//     see below) for bash calls.
//  2. Path scope check for file tools.
//  3. Config denylist patterns.
//  4. Config allowlist patterns.
//  5. Mode-specific resolution: ask → prompt user; allow → deny;
//     yolo → approve.
//
// The interactive prompt path is implemented by the host (TUI / CLI REPL);
// see prompter.go for the Prompter interface.
//
// # The bash denylist is defense-in-depth, NOT a security boundary
//
// The built-in bash denylist below (regexDenylist + the rm -rf target
// list) runs before allow/deny/mode resolution and is not overridable
// by config — but do NOT mistake "not overridable" for "a guarantee."
// It is a small, pattern-based refusal list for the handful of shell
// forms most likely to brick a machine by accident (or on the first,
// laziest attempt by a prompt-injected model). It is trivially evaded
// by anyone who wants to, and it is the ONLY bash protection left once
// a command reaches yolo mode or a session/verb grant. Known bypass
// classes it does not and cannot catch:
//
//   - Quoting / whitespace tricks: rm -rf "$HOME", rm -r${IFS}-f ~.
//   - Variable / expansion indirection: X=/ ; rm -rf "$X", eval, base64
//     | sh, $(printf ...).
//   - Staging: curl … -o /tmp/x; sh /tmp/x (each command looks benign).
//   - Uncovered targets: rm -rf /etc, rm -rf ~/important, mv over a
//     device, chmod on a non-root path — the target list is a
//     hard-coded handful, not "everything dangerous."
//
// A regex denylist over an unbounded shell grammar is a losing game by
// construction; treating it as a boundary is a mistake. The hardened
// posture is allowlist-based execution: run in `allow` mode (or `ask`
// with a Prompter) and grant only the specific commands you intend,
// using the safecmd-guarded prefix allow rules (see policy.go /
// builtin_allow.go). The denylist is the seatbelt, not the brakes.
package permissions

import (
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// regexRule is a denylist entry: a regexp matched verbatim against the
// trimmed bash command, paired with a short user-facing reason.
type regexRule struct {
	pat    *regexp.Regexp
	reason string
}

var regexDenylist = []regexRule{
	{regexp.MustCompile(`\bdd\s+if=\S+\s+of=/dev/`), "refuses to write directly to a device file"},
	{regexp.MustCompile(`\bmkfs(\.[a-z0-9]+)?\b`), "refuses to format a filesystem"},
	{regexp.MustCompile(`\bshred\s+`), "refuses to securely overwrite files"},
	{regexp.MustCompile(`\bwipefs\s+`), "refuses to wipe filesystem signatures"},
	{regexp.MustCompile(`\bchmod\s+-R\s+[0-7]{3,4}\s+/(\s|$)`), "refuses to chmod the entire filesystem root"},
	{regexp.MustCompile(`\bchown\s+-R\s+\S+\s+/(\s|$)`), "refuses to chown the entire filesystem root"},
	{regexp.MustCompile(`\b(curl|wget)\s+\S[^|]*\|\s*(sh|bash|zsh|ash|dash)\b`), "refuses to execute a downloaded script directly"},
	{regexp.MustCompile(`:\s*\(\s*\)\s*\{\s*:\s*\|\s*:\s*&\s*\}\s*;\s*:`), "refuses to execute a fork bomb"},
}

// dangerousRmTargets lists path arguments that, combined with both -r
// and -f flags on rm, trigger a refusal. Compared after normalization.
var dangerousRmTargets = map[string]struct{}{
	"/":        {},
	"/*":       {},
	"~":        {},
	"~/":       {},
	"~/.":      {},
	"~/*":      {},
	"$HOME":    {},
	"$HOME/":   {},
	"${HOME}":  {},
	"${HOME}/": {},
	"/.":       {},
}

// IsBashDenied reports whether command matches any built-in denylist
// pattern. The reason is a short, user-facing string suitable for
// surfacing in a prompt or stderr.
//
// This is best-effort defense-in-depth, not a security boundary: a
// false return means "no built-in pattern matched," NOT "this command
// is safe." See the package doc for the bypass classes it cannot
// catch and why allowlist-based execution is the hardened posture.
func IsBashDenied(command string) (denied bool, reason string) {
	if r := checkDangerousRm(command); r != "" {
		return true, r
	}
	for _, r := range regexDenylist {
		if r.pat.MatchString(command) {
			return true, r.reason
		}
	}
	return false, ""
}

// checkDangerousRm returns a non-empty reason string if command contains
// `rm`-with-recursive-and-force pointed at a destructive target anywhere in
// a simple or compound shell command (&&, ||, ;, |, subshells, wrappers,
// or explicit binary paths such as /bin/rm; #1749). The flag parsing
// intentionally accepts any combination/order (-rf, -fr, -Rfv,
// --recursive --force, etc.).
func checkDangerousRm(command string) string {
	return checkDangerousRmDepth(command, 0)
}

func checkDangerousRmDepth(command string, depth int) string {
	if depth > 4 {
		return ""
	}
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	file, err := parser.Parse(strings.NewReader(command), "")
	if err != nil {
		return checkDangerousRmTokens(strings.Fields(strings.TrimSpace(command)))
	}
	var reason string
	syntax.Walk(file, func(node syntax.Node) bool {
		if reason != "" {
			return false
		}
		call, ok := node.(*syntax.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		tokens := make([]string, 0, len(call.Args))
		for _, w := range call.Args {
			tokens = append(tokens, denylistWordString(w))
		}
		tokens = unwrapCommandTokens(tokens)
		if len(tokens) == 0 {
			return true
		}
		if inner, ok := extractShellDashCScript(tokens); ok {
			if r := checkDangerousRmDepth(inner, depth+1); r != "" {
				reason = r
				return false
			}
			return true
		}
		if r := checkDangerousRmTokens(tokens); r != "" {
			reason = r
			return false
		}
		return true
	})
	return reason
}

// cleanCommandVerb normalizes a shell command token by stripping backslash
// escapes (e.g. `\rm`, `\cp`, `\env`, `\sh`) and taking its basename.
func cleanCommandVerb(tok string) string {
	return filepath.Base(strings.ReplaceAll(tok, `\`, ""))
}

func checkDangerousRmTokens(tokens []string) string {
	if len(tokens) < 3 || cleanCommandVerb(tokens[0]) != "rm" {
		return ""
	}
	hasR, hasF := false, false
	afterDash := false
	var positional []string
	for _, t := range tokens[1:] {
		if afterDash {
			positional = append(positional, t)
			continue
		}
		switch {
		case t == "--":
			afterDash = true
		case t == "--recursive":
			hasR = true
		case t == "--force":
			hasF = true
		case strings.HasPrefix(t, "--"):
			// other long flags (e.g. --no-preserve-root) — ignored
		case strings.HasPrefix(t, "-") && len(t) > 1:
			for _, c := range t[1:] {
				switch c {
				case 'r', 'R':
					hasR = true
				case 'f', 'F':
					hasF = true
				}
			}
		default:
			positional = append(positional, t)
		}
	}
	if !hasR || !hasF {
		return ""
	}
	for _, p := range positional {
		if isDangerousRmTarget(p) {
			return "refuses to recursively delete the filesystem root or $HOME"
		}
	}
	return ""
}

func isDangerousRmTarget(p string) bool {
	if _, bad := dangerousRmTargets[p]; bad {
		return true
	}
	if strings.HasPrefix(p, "/") {
		cleaned := path.Clean(p)
		if _, bad := dangerousRmTargets[cleaned]; bad {
			return true
		}
	}
	return false
}

// denylistWordString flattens a shell word for best-effort denylist
// inspection, preserving literal text, quoted text, and $HOME/${HOME}.
func denylistWordString(w *syntax.Word) string {
	if w == nil {
		return ""
	}
	var sb strings.Builder
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			sb.WriteString(unescapeShellLit(p.Value))
		case *syntax.SglQuoted:
			sb.WriteString(p.Value)
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				writeDenylistWordPart(&sb, inner)
			}
		default:
			writeDenylistWordPart(&sb, part)
		}
	}
	return sb.String()
}

func writeDenylistWordPart(sb *strings.Builder, part syntax.WordPart) {
	switch p := part.(type) {
	case *syntax.Lit:
		sb.WriteString(unescapeShellLit(p.Value))
	case *syntax.ParamExp:
		if p.Param != nil {
			if p.Short {
				sb.WriteByte('$')
				sb.WriteString(p.Param.Value)
			} else {
				sb.WriteString("${")
				sb.WriteString(p.Param.Value)
				sb.WriteByte('}')
			}
		}
	}
}

// unescapeShellLit strips unquoted bash backslash escapes (e.g. `config\.json`
// -> `config.json`, `\rm` -> `rm`) so AST target extraction matches the path
// the shell actually opens.
func unescapeShellLit(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}

// unwrapCommandTokens strips common wrapper verbs (env, command, sudo,
// nohup, nice, time, exec, builtin) and their leading flags/assignments.
func unwrapCommandTokens(tokens []string) []string {
	for len(tokens) > 0 {
		base := cleanCommandVerb(tokens[0])
		switch base {
		case "env":
			i := 1
			for i < len(tokens) {
				t := tokens[i]
				if t == "--" {
					i++
					break
				}
				if splitStr, consumed, ok := envSplitStringArg(t, tokens, i); ok {
					split := splitShellArgTokens(splitStr)
					split = append(split, tokens[i+1+consumed:]...)
					tokens = split
					i = 0
					continue
				}
				if t == "-u" || t == "--unset" || t == "-C" || t == "--chdir" {
					i = min(i+2, len(tokens))
					continue
				}
				if strings.HasPrefix(t, "-") || (strings.Contains(t, "=") && !strings.HasPrefix(t, "/")) {
					i++
					continue
				}
				break
			}
			tokens = tokens[i:]
		case "command", "builtin", "exec", "nohup", "time":
			i := 1
			for i < len(tokens) && strings.HasPrefix(tokens[i], "-") {
				if tokens[i] == "--" {
					i++
					break
				}
				i++
			}
			tokens = tokens[i:]
		case "nice":
			i := 1
			for i < len(tokens) {
				t := tokens[i]
				if t == "--" {
					i++
					break
				}
				if t == "-n" || t == "--adjustment" {
					i = min(i+2, len(tokens))
					continue
				}
				if strings.HasPrefix(t, "-") {
					i++
					continue
				}
				break
			}
			tokens = tokens[i:]
		case "sudo":
			i := 1
			for i < len(tokens) {
				t := tokens[i]
				if t == "--" {
					i++
					break
				}
				if t == "-u" || t == "-g" || t == "-C" || t == "-h" || t == "-p" || t == "-r" || t == "-t" || t == "-U" {
					i = min(i+2, len(tokens))
					continue
				}
				if strings.HasPrefix(t, "-") || (strings.Contains(t, "=") && !strings.HasPrefix(t, "/")) {
					i++
					continue
				}
				break
			}
			tokens = tokens[i:]
		default:
			return tokens
		}
	}
	return tokens
}

// envSplitStringArg extracts the script payload from GNU env's -S / --split-string
// forms, including attached short flags like -S'cmd args' and -iS'cmd args'.
func envSplitStringArg(tok string, tokens []string, idx int) (val string, consumed int, ok bool) {
	if tok == "-S" || tok == "--split-string" {
		if idx+1 < len(tokens) {
			return tokens[idx+1], 1, true
		}
		return "", 0, true
	}
	if strings.HasPrefix(tok, "--split-string=") {
		return strings.TrimPrefix(tok, "--split-string="), 0, true
	}
	if strings.HasPrefix(tok, "-") && !strings.HasPrefix(tok, "--") {
		if sIdx := strings.IndexByte(tok[1:], 'S'); sIdx >= 0 {
			rest := tok[1+sIdx+1:]
			if rest != "" {
				return rest, 0, true
			}
			if idx+1 < len(tokens) {
				return tokens[idx+1], 1, true
			}
			return "", 0, true
		}
	}
	return "", 0, false
}

// splitShellArgTokens parses a quoted env -S payload with mvdan.cc/sh/v3 so
// nested quotes (e.g. `env -S "sh -c 'rm -rf /'"`) stay intact.
func splitShellArgTokens(script string) []string {
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	file, err := parser.Parse(strings.NewReader(script), "")
	if err != nil || len(file.Stmts) == 0 {
		return strings.Fields(script)
	}
	call, ok := file.Stmts[0].Cmd.(*syntax.CallExpr)
	if !ok {
		return strings.Fields(script)
	}
	out := make([]string, 0, len(call.Args))
	for _, w := range call.Args {
		out = append(out, denylistWordString(w))
	}
	return out
}

// extractShellDashCScript extracts the script string from `sh -c '...'`,
// `bash -lc '...'`, and sibling POSIX shells.
func extractShellDashCScript(tokens []string) (string, bool) {
	if len(tokens) < 3 {
		return "", false
	}
	switch cleanCommandVerb(tokens[0]) {
	case "sh", "bash", "dash", "zsh", "ash", "ksh":
	default:
		return "", false
	}
	for i := 1; i < len(tokens); i++ {
		t := tokens[i]
		if t == "--" {
			return "", false
		}
		if t == "-c" || (strings.HasPrefix(t, "-") && !strings.HasPrefix(t, "--") && strings.ContainsRune(t[1:], 'c')) {
			if i+1 < len(tokens) {
				return tokens[i+1], true
			}
			return "", false
		}
		if !strings.HasPrefix(t, "-") {
			return "", false
		}
	}
	return "", false
}
