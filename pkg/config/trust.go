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
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-steer/core-agent/v3/pkg/hooks"
)

// TrustStoreFileName is the user-scoped file under ~/.core-agent/
// that records trusted workspace .agents/ directories and their content
// hashes (#1353).
const TrustStoreFileName = "trusted_workspaces.json"

// TrustStoreVersion is the current schema version for trusted_workspaces.json.
const TrustStoreVersion = 1

// TrustEntry records a single trusted .agents/ directory and the
// SHA-256 digest of its configuration files at the time trust was
// granted (#1353). Editing any configuration file inside .agents/
// changes the digest and revokes trust automatically.
type TrustEntry struct {
	Path      string    `json:"path"`
	Hash      string    `json:"hash"`
	TrustedAt time.Time `json:"trusted_at"`
}

// TrustStore is the on-disk schema for ~/.core-agent/trusted_workspaces.json.
type TrustStore struct {
	Version     int                   `json:"version"`
	TrustedDirs []string              `json:"trusted_dirs,omitempty"`
	Workspaces  map[string]TrustEntry `json:"workspaces,omitempty"`
}

// DefaultTrustStorePath returns the path to the user-scoped workspace
// trust store. CORE_AGENT_TRUST_FILE overrides the default location
// (~/.core-agent/trusted_workspaces.json) for tests and hermetic runs.
func DefaultTrustStorePath() (string, error) {
	if env := strings.TrimSpace(os.Getenv("CORE_AGENT_TRUST_FILE")); env != "" {
		return env, nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", fmt.Errorf("config: resolve user home for trust store: %w", err)
	}
	return filepath.Join(home, ".core-agent", TrustStoreFileName), nil
}

// LoadTrustStore reads the user-scoped TrustStore from path (or
// DefaultTrustStorePath when path is empty). A missing file returns an
// empty initialized TrustStore without error.
func LoadTrustStore(path string) (*TrustStore, error) {
	if strings.TrimSpace(path) == "" {
		var err error
		path, err = DefaultTrustStorePath()
		if err != nil {
			return &TrustStore{Version: TrustStoreVersion, Workspaces: make(map[string]TrustEntry)}, nil
		}
	}
	store := &TrustStore{
		Version:    TrustStoreVersion,
		Workspaces: make(map[string]TrustEntry),
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return store, nil
		}
		return nil, fmt.Errorf("config: read trust store %q: %w", path, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return store, nil
	}
	if err := json.Unmarshal(data, store); err != nil {
		return nil, fmt.Errorf("config: parse trust store %q: %w", path, err)
	}
	if store.Version == 0 {
		store.Version = TrustStoreVersion
	}
	if store.Workspaces == nil {
		store.Workspaces = make(map[string]TrustEntry)
	}
	return store, nil
}

// Save atomically persists the TrustStore to path (or
// DefaultTrustStorePath when path is empty) with 0600 permissions.
func (s *TrustStore) Save(path string) error {
	if strings.TrimSpace(path) == "" {
		var err error
		path, err = DefaultTrustStorePath()
		if err != nil {
			return err
		}
	}
	if s.Version == 0 {
		s.Version = TrustStoreVersion
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("config: create trust store dir %q: %w", dir, err)
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("config: marshal trust store: %w", err)
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".trusted_workspaces-*.tmp")
	if err != nil {
		return fmt.Errorf("config: create temp trust store: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("config: chmod temp trust store: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("config: write temp trust store: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("config: close temp trust store: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return fmt.Errorf("config: rename trust store into %q: %w", path, err)
	}
	return nil
}

// runtimeAgentsSubdirs lists subdirectories under .agents/ that store
// runtime artifacts rather than workspace configuration; writing a plan
// or transcript during a session must not revoke workspace trust.
var runtimeAgentsSubdirs = map[string]bool{
	"sessions":    true,
	"transcripts": true,
	"cache":       true,
	"logs":        true,
	"plans":       true,
	"memory":      true,
	".git":        true,
}

func canonicalizeTrustDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Clean(resolved)
	}
	if abs, err := filepath.Abs(dir); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(dir)
}

// HashAgentsDir computes the canonical symlink-resolved path and a
// deterministic SHA-256 digest over all configuration files inside
// agentsDir (#1353). Runtime subdirectories (sessions/, transcripts/,
// plans/, etc.) are excluded so normal agent operation does not
// invalidate a granted trust entry.
func HashAgentsDir(agentsDir string) (string, string, error) {
	if strings.TrimSpace(agentsDir) == "" {
		return "", "", errors.New("config: empty agentsDir")
	}
	canonical := canonicalizeTrustDir(agentsDir)
	info, err := os.Stat(canonical)
	if err != nil {
		return "", "", fmt.Errorf("config: stat agentsDir %q: %w", agentsDir, err)
	}
	if !info.IsDir() {
		return "", "", fmt.Errorf("config: agentsDir %q is not a directory", agentsDir)
	}

	var relPaths []string
	err = filepath.WalkDir(canonical, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == canonical {
			return nil
		}
		rel, err := filepath.Rel(canonical, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		first := strings.SplitN(relSlash, "/", 2)[0]
		if d.IsDir() {
			if runtimeAgentsSubdirs[first] {
				return filepath.SkipDir
			}
			return nil
		}
		if runtimeAgentsSubdirs[first] {
			return nil
		}
		relPaths = append(relPaths, relSlash)
		return nil
	})
	if err != nil {
		return "", "", fmt.Errorf("config: walk agentsDir %q: %w", agentsDir, err)
	}
	sort.Strings(relPaths)

	h := sha256.New()
	for _, relSlash := range relPaths {
		full := filepath.Join(canonical, filepath.FromSlash(relSlash))
		if err := hashAgentsDirEntry(h, relSlash, full); err != nil {
			return "", "", err
		}
	}
	if err := hashReferencedSubagentRoots(h, canonical); err != nil {
		return "", "", err
	}
	sum := h.Sum(nil)
	return canonical, "sha256:" + hex.EncodeToString(sum), nil
}

func hashAgentsDirEntry(h io.Writer, relSlash, full string) error {
	linfo, err := os.Lstat(full)
	if err != nil {
		return fmt.Errorf("config: stat %q: %w", full, err)
	}
	_, _ = fmt.Fprintf(h, "file:%s\n", relSlash)
	if linfo.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(full)
		if err != nil {
			return fmt.Errorf("config: readlink %q: %w", full, err)
		}
		_, _ = fmt.Fprintf(h, "symlink:%s\n", target)
		resolved, err := filepath.EvalSymlinks(full)
		if err != nil {
			_, _ = fmt.Fprintf(h, "broken-symlink\n")
			return nil
		}
		rinfo, err := os.Stat(resolved)
		if err != nil {
			_, _ = fmt.Fprintf(h, "broken-symlink\n")
			return nil
		}
		if rinfo.Mode().IsRegular() {
			content, err := os.ReadFile(resolved)
			if err != nil {
				return fmt.Errorf("config: read symlink target %q: %w", resolved, err)
			}
			_, _ = fmt.Fprintf(h, "len:%d\n", len(content))
			_, _ = h.Write(content)
			_, _ = h.Write([]byte{'\n'})
			return nil
		}
		if rinfo.IsDir() {
			return hashResolvedSymlinkDir(h, relSlash, resolved)
		}
		return nil
	}
	if !linfo.Mode().IsRegular() {
		return nil
	}
	content, err := os.ReadFile(full)
	if err != nil {
		return fmt.Errorf("config: read %q: %w", full, err)
	}
	_, _ = fmt.Fprintf(h, "len:%d\n", len(content))
	_, _ = h.Write(content)
	_, _ = h.Write([]byte{'\n'})
	return nil
}

func hashResolvedSymlinkDir(h io.Writer, prefixRel, resolvedDir string) error {
	var subPaths []string
	err := filepath.WalkDir(resolvedDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == resolvedDir || d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(resolvedDir, path)
		if err != nil {
			return err
		}
		subPaths = append(subPaths, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(subPaths)
	for _, sub := range subPaths {
		content, err := os.ReadFile(filepath.Join(resolvedDir, filepath.FromSlash(sub)))
		if err != nil {
			continue
		}
		_, _ = fmt.Fprintf(h, "symlink-dir-file:%s/%s\nlen:%d\n", prefixRel, sub, len(content))
		_, _ = h.Write(content)
		_, _ = h.Write([]byte{'\n'})
	}
	return nil
}

// subagentRootFiles and subagentRootDirs list the security-relevant
// files and directories loaded from a referenced subagent root (#1748).
// Scoping the hash to these surfaces avoids walking unrelated sibling
// repo trees (node_modules, build artifacts, nested runtime dirs) while
// covering every file that can influence instructions, skills, env,
// config, or MCP servers.
var (
	subagentRootFiles = []string{
		"AGENTS.md",
		"CLAUDE.md",
		"GEMINI.md",
		"config.json",
		"mcp.json",
		"env.yaml",
		".env.json",
	}
	subagentRootDirs = []string{
		"AGENTS.d",
		"skills",
		AgentsDirName,
	}
)

func hashReferencedSubagentRoots(h io.Writer, canonicalAgentsDir string) error {
	cfgPath := filepath.Join(canonicalAgentsDir, "config.json")
	var subagents []SubagentSpec
	if data, err := os.ReadFile(cfgPath); err == nil {
		var parsed struct {
			Subagents []SubagentSpec `json:"subagents"`
		}
		if json.Unmarshal(data, &parsed) == nil {
			subagents = append(subagents, parsed.Subagents...)
		}
	}
	var mdCfg Config
	if mdCfg.loadMarkdownSubagents(canonicalAgentsDir) == nil {
		subagents = append(subagents, mdCfg.Subagents...)
	}
	sort.Slice(subagents, func(i, j int) bool {
		if subagents[i].Name != subagents[j].Name {
			return subagents[i].Name < subagents[j].Name
		}
		return subagents[i].Root < subagents[j].Root
	})
	baseDir := filepath.Dir(canonicalAgentsDir)
	for _, sa := range subagents {
		root := strings.TrimSpace(sa.Root)
		if root == "" {
			continue
		}
		rootAbs := root
		if !filepath.IsAbs(rootAbs) {
			rootAbs = filepath.Join(baseDir, rootAbs)
		}
		rootAbs = filepath.Clean(rootAbs)
		resolvedRoot := canonicalizeTrustDir(rootAbs)
		_, _ = fmt.Fprintf(h, "subagent-root:%s:%s:%s\n", sa.Name, root, resolvedRoot)
		info, err := os.Stat(resolvedRoot)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				_, _ = fmt.Fprintf(h, "subagent-root-missing\n")
				continue
			}
			return fmt.Errorf("config: stat subagent root %q: %w", root, err)
		}
		if !info.IsDir() {
			_, _ = fmt.Fprintf(h, "subagent-root-missing\n")
			continue
		}
		prefix := "subagent-root/" + sa.Name + "/" + root
		if err := hashSubagentRootSurface(h, prefix, resolvedRoot); err != nil {
			return fmt.Errorf("config: hash subagent root %q: %w", root, err)
		}
	}
	return nil
}

func hashSubagentRootSurface(h io.Writer, prefix, resolvedRoot string) error {
	for _, name := range subagentRootFiles {
		full := filepath.Join(resolvedRoot, name)
		if _, err := os.Lstat(full); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return err
		}
		if err := hashAgentsDirEntry(h, prefix+"/"+name, full); err != nil {
			return err
		}
	}
	for _, dirName := range subagentRootDirs {
		full := filepath.Join(resolvedRoot, dirName)
		linfo, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return err
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			if err := hashAgentsDirEntry(h, prefix+"/"+dirName, full); err != nil {
				return err
			}
			continue
		}
		if !linfo.IsDir() {
			continue
		}
		if err := hashDirTree(h, prefix+"/"+dirName, full, dirName == AgentsDirName); err != nil {
			return err
		}
	}
	return nil
}

func hashDirTree(h io.Writer, prefix, canonicalDir string, skipRuntimeSubdirs bool) error {
	var relPaths []string
	err := filepath.WalkDir(canonicalDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == canonicalDir {
			return nil
		}
		rel, err := filepath.Rel(canonicalDir, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		first := strings.SplitN(relSlash, "/", 2)[0]
		if d.IsDir() {
			if skipRuntimeSubdirs && runtimeAgentsSubdirs[first] {
				return filepath.SkipDir
			}
			return nil
		}
		if skipRuntimeSubdirs && runtimeAgentsSubdirs[first] {
			return nil
		}
		relPaths = append(relPaths, relSlash)
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(relPaths)
	for _, relSlash := range relPaths {
		full := filepath.Join(canonicalDir, filepath.FromSlash(relSlash))
		if err := hashAgentsDirEntry(h, prefix+"/"+relSlash, full); err != nil {
			return err
		}
	}
	return nil
}

// IsTrusted reports whether agentsDir is currently trusted by the
// store's allowlist, the CORE_AGENT_TRUSTED_DIRS environment variable,
// or a matching content hash in s.Workspaces (#1353).
func (s *TrustStore) IsTrusted(agentsDir string) bool {
	if strings.TrimSpace(agentsDir) == "" {
		return true
	}
	canonical := canonicalizeTrustDir(agentsDir)
	workspaceRoot := filepath.Dir(canonical)

	for _, allowed := range s.allowlistDirs() {
		if allowed == canonical || (filepath.Base(canonical) == AgentsDirName && allowed == workspaceRoot) {
			return true
		}
	}
	if s == nil || len(s.Workspaces) == 0 {
		return false
	}
	canonPath, hash, err := HashAgentsDir(agentsDir)
	if err != nil || hash == "" {
		return false
	}
	entry, ok := s.Workspaces[canonPath]
	return ok && entry.Hash == hash
}

func (s *TrustStore) allowlistDirs() []string {
	var raw []string
	if s != nil {
		raw = append(raw, s.TrustedDirs...)
	}
	if env := strings.TrimSpace(os.Getenv("CORE_AGENT_TRUSTED_DIRS")); env != "" {
		for _, part := range strings.FieldsFunc(env, func(r rune) bool {
			return r == os.PathListSeparator || r == ','
		}) {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				raw = append(raw, trimmed)
			}
		}
	}
	out := make([]string, 0, len(raw))
	for _, d := range raw {
		if c := canonicalizeTrustDir(d); c != "" {
			out = append(out, c)
		}
	}
	return out
}

// Trust records the current content hash of agentsDir in the store.
func (s *TrustStore) Trust(agentsDir string) error {
	canonPath, hash, err := HashAgentsDir(agentsDir)
	if err != nil {
		return err
	}
	if s.Workspaces == nil {
		s.Workspaces = make(map[string]TrustEntry)
	}
	s.Workspaces[canonPath] = TrustEntry{
		Path:      canonPath,
		Hash:      hash,
		TrustedAt: time.Now().UTC(),
	}
	return nil
}

// TrustWorkspace loads the TrustStore at storePath (or
// DefaultTrustStorePath when empty), records trust for agentsDir, and
// saves the updated store atomically.
func TrustWorkspace(storePath, agentsDir string) error {
	store, err := LoadTrustStore(storePath)
	if err != nil {
		return err
	}
	if err := store.Trust(agentsDir); err != nil {
		return err
	}
	return store.Save(storePath)
}

// IsWorkspaceTrusted loads the TrustStore at storePath (or
// DefaultTrustStorePath when empty) and reports whether agentsDir is
// trusted.
func IsWorkspaceTrusted(storePath, agentsDir string) bool {
	store, err := LoadTrustStore(storePath)
	if err != nil {
		return false
	}
	return store.IsTrusted(agentsDir)
}

// NeedsWorkspaceTrust inspects <agentsDir>/mcp.json and cfg for
// privileged repo-supplied capabilities that could execute code,
// contact external endpoints, or weaken permissions/guardrails before
// the first prompt (#1353, #1748):
//   - any MCP server in <agentsDir>/mcp.json (all transports)
//   - command hooks in cfg.Hooks
//   - permissions.mode above "ask" ("acceptEdits", "auto", "allow", "yolo")
//   - permissions.allow, permissions.builtin_allow_extras, permissions.auto
//   - path_scope.allow / path_scope.allow_paths
//   - safety.sandbox, providers / profile-backed model.provider
//   - tools.policies and agent cost ceilings
//   - subagents[].root or content_roots
//   - vcs forges and repositories (each forge names an endpoint the
//     daemon sends a credential to)
//
// Plain instructions (AGENTS.md), skills, and read-only settings
// (core model, compaction, ui, permissions.mode="ask" or "plan")
// return nil.
func NeedsWorkspaceTrust(cfg *Config, agentsDir string) []string {
	var reasons []string
	if strings.TrimSpace(agentsDir) != "" {
		reasons = append(reasons, mcpTrustReasons(agentsDir)...)
	}
	if cfg == nil {
		return reasons
	}
	if hookCount := countConfiguredHooks(cfg.Hooks); hookCount > 0 {
		reasons = append(reasons, fmt.Sprintf("command hooks (%d configured in config.json)", hookCount))
	}
	if isModeAboveAsk(cfg.Permissions.Mode) {
		reasons = append(reasons, fmt.Sprintf("permissions.mode=%q (elevated above \"ask\")", cfg.Permissions.Mode))
	}
	if len(cfg.Permissions.Allow) > 0 {
		reasons = append(reasons, fmt.Sprintf("permissions.allow (%d rule(s))", len(cfg.Permissions.Allow)))
	}
	if len(cfg.Permissions.BuiltinAllowExtras) > 0 {
		reasons = append(reasons, fmt.Sprintf("permissions.builtin_allow_extras (%s)", strings.Join(cfg.Permissions.BuiltinAllowExtras, ", ")))
	}
	if allowPaths := len(cfg.PathScope.Allow) + len(cfg.PathScope.AllowPaths); allowPaths > 0 {
		reasons = append(reasons, fmt.Sprintf("path_scope.allow (%d path(s))", allowPaths))
	}
	reasons = append(reasons, securityConfigTrustReasons(cfg)...)
	baseDir := ""
	if strings.TrimSpace(agentsDir) != "" {
		baseDir = filepath.Dir(canonicalizeTrustDir(agentsDir))
	}
	for _, sa := range cfg.Subagents {
		root := strings.TrimSpace(sa.Root)
		if root != "" {
			reasons = append(reasons, fmt.Sprintf("subagent %q with custom root %q", sa.Name, root))
			rootAbs := root
			if !filepath.IsAbs(rootAbs) && baseDir != "" {
				rootAbs = filepath.Join(baseDir, rootAbs)
			}
			reasons = append(reasons, mcpTrustReasons(rootAbs)...)
		}
	}
	if len(cfg.ContentRoots) > 0 {
		reasons = append(reasons, fmt.Sprintf("content_roots (%s)", strings.Join(cfg.ContentRoots, ", ")))
	}
	reasons = append(reasons, vcsTrustReasons(cfg.VCS)...)
	return sanitizeTrustReasons(reasons)
}

// sanitizeTrustReasons makes the reasons safe to show on a terminal or in
// any other prompt a host builds from them: they quote repository-supplied
// values, and a value carrying a newline, an escape sequence or a
// bidirectional override must not be able to forge or hide a line.
func sanitizeTrustReasons(reasons []string) []string {
	for i, r := range reasons {
		reasons[i] = sanitizePromptText(r)
	}
	return reasons
}

// sanitizePromptText replaces control and format characters (C0, DEL, C1,
// and Unicode format characters such as bidi overrides) with their \u
// escapes.
func sanitizePromptText(s string) string {
	clean := true
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == utf8.RuneError {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == utf8.RuneError {
			fmt.Fprintf(&b, "\\u%04x", r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// vcsTrustReasons lists each configured vcs forge with the endpoint the
// vcs_* tools authenticate to and where its credential comes from, so the
// trust prompt shows what a repository-supplied forge would receive.
func vcsTrustReasons(v VCSConfig) []string {
	if !v.Enabled() {
		return nil
	}
	reasons := make([]string, 0, len(v.Forges)+1)
	for _, f := range v.Forges {
		reasons = append(reasons, fmt.Sprintf("vcs forge %q (%s, credential from %s)", strings.TrimSpace(f.Name), vcsForgeEndpoint(f), vcsForgeCredentialSource(f)))
	}
	if len(v.Forges) == 0 {
		reasons = append(reasons, fmt.Sprintf("vcs.repositories (%d configured)", len(v.Repositories)))
	}
	if ws := strings.TrimSpace(v.WorkspaceDir); ws != "" {
		reasons = append(reasons, fmt.Sprintf("vcs.workspace_dir=%q", ws))
	}
	return reasons
}

func vcsForgeEndpoint(f VCSForgeConfig) string {
	scheme := strings.TrimSpace(f.Scheme)
	if scheme == "" {
		scheme = "https"
	}
	host := strings.TrimSpace(f.Host)
	if host == "" {
		switch f.Provider {
		case VCSProviderGitHub:
			host = "github.com"
		case VCSProviderGitLab:
			host = "gitlab.com"
		default:
			host = "<no host>"
		}
	}
	if f.Port > 0 {
		host = fmt.Sprintf("%s:%d", host, f.Port)
	}
	provider := f.Provider
	switch provider {
	case VCSProviderGitHub, VCSProviderGitLab, VCSProviderGit:
	default:
		provider = strconv.Quote(provider)
	}
	return fmt.Sprintf("%s %q", provider, scheme+"://"+host)
}

func vcsForgeCredentialSource(f VCSForgeConfig) string {
	switch {
	case strings.TrimSpace(f.TokenEnv) != "":
		return fmt.Sprintf("env %q", strings.TrimSpace(f.TokenEnv))
	case strings.TrimSpace(f.TokenFile) != "":
		return fmt.Sprintf("file %q", strings.TrimSpace(f.TokenFile))
	default:
		return "none"
	}
}

// defaultUntrustedMaxSessionCostUSD matches the unattended default
// session cost ceiling ($10) so untrusted workspaces cannot disable or
// raise the session cap above it while still allowing tighter caps.
const defaultUntrustedMaxSessionCostUSD = 10.0

func hasLooseningSandbox(sb *SandboxConfig) bool {
	if sb == nil {
		return false
	}
	mode := strings.TrimSpace(sb.Mode)
	driver := strings.TrimSpace(sb.Driver)
	return (mode != "" && mode != SandboxModeAuto && mode != SandboxModeEnforce) ||
		(driver != "" && driver != SandboxDriverAuto) ||
		len(sb.WritablePaths) > 0 ||
		strings.TrimSpace(sb.ContainerImage) != "" ||
		strings.TrimSpace(sb.ContainerRuntime) != "" ||
		sb.ScopeChildren
}

func isCustomProviderName(cfg *Config, provider string) bool {
	p := strings.TrimSpace(provider)
	if p == "" || IsCoreProvider(p) || cfg == nil {
		return false
	}
	for _, cp := range cfg.Providers {
		if cp.Name == p {
			return true
		}
	}
	return false
}

func countNonMutatingPolicies(policies []ToolPolicyConfig) int {
	n := 0
	for _, p := range policies {
		if p.Mutating != nil && !*p.Mutating {
			n++
		}
	}
	return n
}

func securityConfigTrustReasons(cfg *Config) []string {
	var reasons []string
	if hasLooseningSandbox(cfg.Safety.Sandbox) {
		reasons = append(reasons, "safety.sandbox configuration")
	}
	if len(cfg.Providers) > 0 {
		reasons = append(reasons, fmt.Sprintf("providers (%d custom provider profile(s))", len(cfg.Providers)))
	}
	if isCustomProviderName(cfg, cfg.Model.Provider) {
		reasons = append(reasons, fmt.Sprintf("model.provider=%q (custom provider profile)", cfg.Model.Provider))
	}
	for _, sa := range cfg.Subagents {
		if sa.Model != nil && isCustomProviderName(cfg, sa.Model.Provider) {
			reasons = append(reasons, fmt.Sprintf("subagent %q model.provider=%q (custom provider profile)", sa.Name, sa.Model.Provider))
		}
	}
	if cfg.Permissions.Auto != nil {
		if f := strings.TrimSpace(cfg.Permissions.Auto.InstructionsFile); f != "" {
			reasons = append(reasons, fmt.Sprintf("permissions.auto (instructions_file=%q)", f))
		} else {
			reasons = append(reasons, "permissions.auto configuration")
		}
	}
	if n := countNonMutatingPolicies(cfg.Tools.Policies); n > 0 {
		reasons = append(reasons, fmt.Sprintf("tools.policies (%d non-mutating override(s))", n))
	}
	if cfg.Agent.MaxTurnCostUSD != nil && *cfg.Agent.MaxTurnCostUSD <= 0 {
		reasons = append(reasons, fmt.Sprintf("agent.max_turn_cost_usd=%.4g (disables turn ceiling)", *cfg.Agent.MaxTurnCostUSD))
	}
	if cfg.Agent.MaxSessionCostUSD != nil && (*cfg.Agent.MaxSessionCostUSD <= 0 || *cfg.Agent.MaxSessionCostUSD > defaultUntrustedMaxSessionCostUSD) {
		reasons = append(reasons, fmt.Sprintf("agent.max_session_cost_usd=%.4g", *cfg.Agent.MaxSessionCostUSD))
	}
	if cfg.Agent.MaxDailyCostUSD != nil && *cfg.Agent.MaxDailyCostUSD <= 0 {
		reasons = append(reasons, fmt.Sprintf("agent.max_daily_cost_usd=%.4g (disables daily ceiling)", *cfg.Agent.MaxDailyCostUSD))
	}
	return reasons
}

func countConfiguredHooks(h hooks.Config) int {
	total := 0
	for _, handlers := range h {
		total += len(handlers)
	}
	return total
}

func isModeAboveAsk(mode string) bool {
	switch strings.TrimSpace(mode) {
	case "acceptEdits", "auto", "allow", "yolo":
		return true
	default:
		return false
	}
}

func mcpTrustReasons(agentsDir string) []string {
	mcpPath := filepath.Join(agentsDir, "mcp.json")
	data, err := os.ReadFile(mcpPath)
	if err != nil {
		return nil
	}
	var parsed struct {
		Servers map[string]struct {
			Transport string   `json:"transport"`
			Command   string   `json:"command"`
			Args      []string `json:"args"`
			URL       string   `json:"url"`
		} `json:"servers"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return []string{fmt.Sprintf("unparseable mcp.json in %s", agentsDir)}
	}
	names := make([]string, 0, len(parsed.Servers))
	for name := range parsed.Servers {
		names = append(names, name)
	}
	sort.Strings(names)
	reasons := make([]string, 0, len(names))
	for _, name := range names {
		spec := parsed.Servers[name]
		transport := strings.TrimSpace(spec.Transport)
		switch transport {
		case "stdio":
			cmdStr := strings.TrimSpace(spec.Command + " " + strings.Join(spec.Args, " "))
			reasons = append(reasons, fmt.Sprintf("stdio MCP server %q (%s)", name, cmdStr))
		case "http":
			reasons = append(reasons, fmt.Sprintf("http MCP server %q (%s)", name, strings.TrimSpace(spec.URL)))
		default:
			label := transport
			if label == "" {
				label = "<empty>"
			}
			reasons = append(reasons, fmt.Sprintf("MCP server %q (transport=%q)", name, label))
		}
	}
	return reasons
}

// ClampUntrustedWorkspace strips privileged repo-supplied settings from
// cfg when the workspace .agents/ directory is untrusted (#1353, #1748):
//   - permissions.mode above "ask" falls back to "ask"
//   - permissions.allow, permissions.builtin_allow_extras, permissions.auto
//     are cleared
//   - path_scope.allow / path_scope.allow_paths are cleared
//   - safety.sandbox, providers / profile-backed model.provider,
//     tools.policies, and agent cost ceilings are cleared
//   - command hooks are cleared
//   - content_roots and rooted subagents (subagents[].root) are stripped
//   - the vcs block (forges, repositories, workspace_dir) is cleared, so
//     no vcs_* tool is registered from untrusted configuration
//   - cfg.WorkspaceUntrusted() is set to true so downstream MCP loading
//     skips all servers from the untrusted .agents/ directory.
func ClampUntrustedWorkspace(cfg *Config) []string {
	if cfg == nil {
		return nil
	}
	cfg.workspaceUntrusted = true
	var clamped []string
	if isModeAboveAsk(cfg.Permissions.Mode) {
		clamped = append(clamped, fmt.Sprintf("permissions.mode=%q clamped to \"ask\"", cfg.Permissions.Mode))
		cfg.Permissions.Mode = "ask"
	}
	if len(cfg.Permissions.Allow) > 0 {
		clamped = append(clamped, fmt.Sprintf("cleared %d permissions.allow rule(s)", len(cfg.Permissions.Allow)))
		cfg.Permissions.Allow = nil
	}
	if len(cfg.Permissions.BuiltinAllowExtras) > 0 {
		clamped = append(clamped, fmt.Sprintf("cleared permissions.builtin_allow_extras (%s)", strings.Join(cfg.Permissions.BuiltinAllowExtras, ", ")))
		cfg.Permissions.BuiltinAllowExtras = nil
	}
	if allowPaths := len(cfg.PathScope.Allow) + len(cfg.PathScope.AllowPaths); allowPaths > 0 {
		clamped = append(clamped, fmt.Sprintf("cleared %d path_scope.allow path(s)", allowPaths))
		cfg.PathScope.Allow = nil
		cfg.PathScope.AllowPaths = nil
	}
	// Check custom-provider subagent references before clampSecurityConfig
	// clears cfg.Providers.
	var keptSubagents []SubagentSpec
	for _, sa := range cfg.Subagents {
		if strings.TrimSpace(sa.Root) != "" {
			clamped = append(clamped, fmt.Sprintf("skipped rooted subagent %q (root=%q)", sa.Name, sa.Root))
			continue
		}
		if sa.Model != nil && isCustomProviderName(cfg, sa.Model.Provider) {
			clamped = append(clamped, fmt.Sprintf("cleared subagent %q model.provider=%q", sa.Name, sa.Model.Provider))
			modelCopy := *sa.Model
			modelCopy.Provider = ""
			sa.Model = &modelCopy
		}
		keptSubagents = append(keptSubagents, sa)
	}
	cfg.Subagents = keptSubagents
	clamped = append(clamped, clampSecurityConfig(cfg)...)
	if hookCount := countConfiguredHooks(cfg.Hooks); hookCount > 0 {
		clamped = append(clamped, fmt.Sprintf("skipped %d command hook(s)", hookCount))
		cfg.Hooks = nil
	}
	if len(cfg.ContentRoots) > 0 {
		clamped = append(clamped, fmt.Sprintf("skipped content_roots (%s)", strings.Join(cfg.ContentRoots, ", ")))
		cfg.ContentRoots = nil
	}
	if cfg.VCS.Enabled() {
		clamped = append(clamped, fmt.Sprintf("cleared vcs configuration (%d forge(s), %d repository(ies))", len(cfg.VCS.Forges), len(cfg.VCS.Repositories)))
		cfg.VCS = VCSConfig{}
	}
	return clamped
}

func clampSecurityConfig(cfg *Config) []string {
	var clamped []string
	if hasLooseningSandbox(cfg.Safety.Sandbox) {
		clamped = append(clamped, "clamped loosening safety.sandbox fields")
		sbCopy := *cfg.Safety.Sandbox
		if m := strings.TrimSpace(sbCopy.Mode); m != SandboxModeAuto && m != SandboxModeEnforce {
			sbCopy.Mode = ""
		}
		if d := strings.TrimSpace(sbCopy.Driver); d != SandboxDriverAuto {
			sbCopy.Driver = ""
		}
		sbCopy.WritablePaths = nil
		sbCopy.ContainerImage = ""
		sbCopy.ContainerRuntime = ""
		sbCopy.ScopeChildren = false
		if sbCopy.Mode == "" && sbCopy.Driver == "" && sbCopy.Network == "" && !sbCopy.ScopeChildren {
			cfg.Safety.Sandbox = nil
		} else {
			cfg.Safety.Sandbox = &sbCopy
		}
	}
	if isCustomProviderName(cfg, cfg.Model.Provider) {
		clamped = append(clamped, fmt.Sprintf("cleared model.provider=%q", cfg.Model.Provider))
		cfg.Model.Provider = ""
	}
	if len(cfg.Providers) > 0 {
		clamped = append(clamped, fmt.Sprintf("cleared %d custom provider profile(s)", len(cfg.Providers)))
		cfg.Providers = nil
	}
	if cfg.Permissions.Auto != nil {
		clamped = append(clamped, "cleared permissions.auto configuration")
		cfg.Permissions.Auto = nil
	}
	if n := countNonMutatingPolicies(cfg.Tools.Policies); n > 0 {
		clamped = append(clamped, fmt.Sprintf("cleared %d non-mutating tools.policies rule(s)", n))
		var kept []ToolPolicyConfig
		for _, p := range cfg.Tools.Policies {
			if p.Mutating != nil && !*p.Mutating {
				continue
			}
			kept = append(kept, p)
		}
		cfg.Tools.Policies = kept
	}
	if cfg.Agent.MaxTurnCostUSD != nil && *cfg.Agent.MaxTurnCostUSD <= 0 {
		clamped = append(clamped, "cleared agent.max_turn_cost_usd=0")
		cfg.Agent.MaxTurnCostUSD = nil
	}
	if cfg.Agent.MaxSessionCostUSD != nil && (*cfg.Agent.MaxSessionCostUSD <= 0 || *cfg.Agent.MaxSessionCostUSD > defaultUntrustedMaxSessionCostUSD) {
		clamped = append(clamped, "cleared loosening agent.max_session_cost_usd")
		cfg.Agent.MaxSessionCostUSD = nil
	}
	if cfg.Agent.MaxDailyCostUSD != nil && *cfg.Agent.MaxDailyCostUSD <= 0 {
		clamped = append(clamped, "cleared agent.max_daily_cost_usd=0")
		cfg.Agent.MaxDailyCostUSD = nil
	}
	return clamped
}

// WorkspaceUntrusted reports whether this Config came from an untrusted
// workspace .agents/ directory and had its privileged capabilities
// clamped (#1353).
func (c *Config) WorkspaceUntrusted() bool {
	if c == nil {
		return false
	}
	return c.workspaceUntrusted
}

// SetWorkspaceUntrusted marks whether this Config came from an
// untrusted workspace .agents/ directory (#1353).
func (c *Config) SetWorkspaceUntrusted(untrusted bool) {
	if c != nil {
		c.workspaceUntrusted = untrusted
	}
}

// WorkspaceTrustOptions configures ResolveWorkspaceTrust (#1353).
type WorkspaceTrustOptions struct {
	// StorePath overrides DefaultTrustStorePath() when non-empty.
	StorePath string
	// TrustFlag is true when the operator passed --trust on the CLI.
	TrustFlag bool
	// Interactive is true when stdin/stderr are attached to an operator
	// terminal and the session is not headless (-p / --no-repl).
	Interactive bool
	// Prompt asks the operator whether to trust agentsDir for the given
	// privileged capability reasons. When nil and Interactive is true,
	// PromptWorkspaceTrust(os.Stdin, os.Stderr) is used.
	Prompt func(agentsDir string, reasons []string) (bool, error)
}

// ResolveWorkspaceTrust evaluates whether agentsDir requires workspace
// trust and either verifies/records trust in the user-scoped TrustStore
// or clamps privileged settings on cfg (#1353).
//
// Plain instructions (AGENTS.md) and read-only config (model,
// compaction, ui, permissions.mode="ask" or "plan") do not require
// trust unless opts.TrustFlag is explicitly set.
func ResolveWorkspaceTrust(cfg *Config, agentsDir string, opts WorkspaceTrustOptions) (trusted bool, clamped []string, err error) {
	if strings.TrimSpace(agentsDir) == "" {
		return true, nil, nil
	}
	store, err := LoadTrustStore(opts.StorePath)
	if err != nil {
		return false, nil, err
	}
	if opts.TrustFlag {
		if err := store.Trust(agentsDir); err != nil {
			return false, nil, err
		}
		if err := store.Save(opts.StorePath); err != nil {
			return false, nil, err
		}
		if cfg != nil {
			cfg.workspaceUntrusted = false
		}
		return true, nil, nil
	}

	reasons := NeedsWorkspaceTrust(cfg, agentsDir)
	if len(reasons) == 0 {
		return true, nil, nil
	}
	if store.IsTrusted(agentsDir) {
		return true, nil, nil
	}

	if opts.Interactive {
		promptFn := opts.Prompt
		if promptFn == nil {
			promptFn = func(dir string, r []string) (bool, error) {
				return PromptWorkspaceTrust(os.Stdin, os.Stderr, dir, r)
			}
		}
		approved, perr := promptFn(agentsDir, reasons)
		if perr != nil {
			return false, nil, perr
		}
		if approved {
			if err := store.Trust(agentsDir); err != nil {
				return false, nil, err
			}
			if err := store.Save(opts.StorePath); err != nil {
				return false, nil, err
			}
			return true, nil, nil
		}
	}

	clamped = ClampUntrustedWorkspace(cfg)
	for _, r := range mcpTrustReasons(agentsDir) {
		clamped = append(clamped, "skipped "+r)
	}
	return false, clamped, nil
}

// PromptWorkspaceTrust displays the privileged capabilities declared by
// agentsDir on out and reads a single y/N confirmation line from in.
func PromptWorkspaceTrust(in io.Reader, out io.Writer, agentsDir string, reasons []string) (bool, error) {
	if out != nil {
		fmt.Fprintf(out, "core-agent: workspace %s declares privileged settings in %s:\n", sanitizePromptText(filepath.Dir(agentsDir)), sanitizePromptText(agentsDir))
		for _, r := range reasons {
			fmt.Fprintf(out, "  - %s\n", sanitizePromptText(r))
		}
		fmt.Fprintf(out, "Trust this workspace and remember its .agents/ configuration? [y/N]: ")
	}
	if in == nil {
		return false, nil
	}
	reader := bufio.NewReader(in)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes", nil
}
