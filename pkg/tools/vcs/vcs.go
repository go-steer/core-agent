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

// Package vcs implements the built-in vcs_* tool suite for shell-free GitOps
// workflows over go-steer/core-vcs (#1490).
package vcs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/go-steer/core-vcs/providers"
	corevcs "github.com/go-steer/core-vcs/vcs"
	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"

	"github.com/go-steer/core-agent/v3/pkg/childenv"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
)

// EventKind identifies a typed VCS audit event emitted on outward-facing
// repository actions (#1490).
const (
	EventKindPublished = "vcs.published"
	EventKindProposed  = "vcs.proposed"
)

// Event is a structured audit event emitted by vcs_publish and vcs_propose.
type Event struct {
	Kind       string `json:"kind"`
	Forge      string `json:"forge"`
	Repository string `json:"repository"`
	Branch     string `json:"branch,omitempty"`
	Revision   string `json:"revision,omitempty"`
	Number     int    `json:"number,omitempty"`
	URL        string `json:"url,omitempty"`
	AppName    string `json:"app_name,omitempty"`
	UserID     string `json:"user_id,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
}

// EventSink receives typed VCS events emitted by vcs_publish and vcs_propose.
type EventSink func(ctx context.Context, ev Event)

var allToolNames = []string{
	"vcs_capabilities",
	"vcs_clone",
	"vcs_status",
	"vcs_diff",
	"vcs_log",
	"vcs_commit",
	"vcs_publish",
	"vcs_propose",
	"vcs_proposal_view",
	"vcs_proposal_list",
	"vcs_proposal_comment",
}

// ToolNames returns a fresh copy of the canonical vcs_* tool names.
func ToolNames() []string {
	return slices.Clone(allToolNames)
}

// IsToolName reports whether name is one of the canonical vcs_* tool names.
func IsToolName(name string) bool {
	return slices.Contains(allToolNames, name)
}

// Option configures Build.
type Option func(*buildOpts)

type buildOpts struct {
	registry    *corevcs.Registry
	getenv      func(string) string
	eventSink   EventSink
	reservedEnv []string
}

// WithRegistry overrides the provider registry used to resolve forges.
func WithRegistry(reg *corevcs.Registry) Option {
	return func(o *buildOpts) { o.registry = reg }
}

// WithGetenv overrides the environment lookup used for token_env credentials.
func WithGetenv(fn func(string) string) Option {
	return func(o *buildOpts) { o.getenv = fn }
}

// WithReservedEnv names environment variables that hold a credential the
// host binds outside the config (for example the variable named by
// core-agent's --attach-token flag). A forge token_env naming one of them
// is refused like one another config setting already uses.
func WithReservedEnv(names ...string) Option {
	return func(o *buildOpts) { o.reservedEnv = append(o.reservedEnv, names...) }
}

// WithEventSink registers a callback invoked after a successful vcs_publish or
// vcs_propose call.
func WithEventSink(sink EventSink) Option {
	return func(o *buildOpts) { o.eventSink = sink }
}

// Suite holds the catalog and in-memory workspace state for a configured VCS
// tool suite.
//
// Working copies belong to a session tree (SessionTree): a root session and
// its ":sub:" subagent sessions share them, and other root sessions (other
// callers of a multi-session daemon) get their own under a per-session
// directory. Every tool call that touches a working copy holds that copy's
// lock for the whole operation, so a re-clone cannot delete a tree another
// call is reading or committing in. Nothing removes a session's working
// copy except a vcs_clone of the same repository in the same tree;
// noteNewSessionDir warns when they accumulate.
type Suite struct {
	catalog      *corevcs.Catalog
	gate         *permissions.Gate
	workspaceDir string
	// protectedDirs are directories a working copy must never be or
	// contain: the working directory and project root the suite was built
	// for, the user's home directory and the filesystem root.
	protectedDirs []string
	// projectDirs are the working directory and project root, lexically.
	// A workspace_dir inside one must not be reached through a symbolic
	// link, because a checked-out repository controls those components.
	projectDirs []string
	// foldCase compares paths case-insensitively, as the default macOS
	// and Windows filesystems do.
	foldCase   bool
	policy     corevcs.Policy
	identities map[string]corevcs.Identity
	eventSink  EventSink
	mu         sync.Mutex
	// workspaces and locks are keyed by the working copy's destination
	// directory, so two keys can never name one directory.
	workspaces map[string]*corevcs.Workspace
	locks      map[string]*sync.Mutex
	// warn logs the accumulation warning (slog.Warn; replaced in tests).
	warn      func(msg string, args ...any)
	warnMu    sync.Mutex
	warnAbove int
}

// Build constructs the vcs_* tools declared by cfg.VCS. When cfg is nil or
// cfg.VCS.Repositories is empty, Build returns (nil, nil) so deployments with
// no VCS configuration register no vcs_* tools.
func Build(cfg *config.Config, gate *permissions.Gate, cwd string, opts ...Option) ([]tool.Tool, error) {
	suite, tools, err := BuildSuite(cfg, gate, cwd, opts...)
	_ = suite
	return tools, err
}

// BuildSuite constructs the Suite and the enabled vcs_* tools.
func BuildSuite(cfg *config.Config, gate *permissions.Gate, cwd string, opts ...Option) (*Suite, []tool.Tool, error) {
	if cfg == nil || !cfg.VCS.Enabled() {
		return nil, nil, nil
	}
	if gate == nil {
		return nil, nil, errors.New("vcs: gate is required")
	}
	if err := cfg.ValidateVCS(); err != nil {
		return nil, nil, err
	}

	bo := buildOpts{
		getenv: os.Getenv,
	}
	for _, o := range opts {
		if o != nil {
			o(&bo)
		}
	}
	if bo.registry == nil {
		bo.registry = providers.NewRegistry()
	}
	if bo.getenv == nil {
		bo.getenv = os.Getenv
	}

	if err := checkForgeTokenEnv(cfg, bo.reservedEnv); err != nil {
		return nil, nil, err
	}
	// The forge tokens are daemon credentials: no child process (bash, a
	// stdio MCP server, a hook) inherits them, whichever host built the
	// suite. cmd/core-agent also withholds every Config.EnvRefs name;
	// library hosts (compose.Run) rely on this. Add-only and idempotent.
	for _, f := range cfg.VCS.Forges {
		childenv.Withhold(strings.TrimSpace(f.TokenEnv))
	}
	creds := forgeCredentialSources{
		getenv:      bo.getenv,
		gate:        gate,
		configFiles: newFileSet(cfg.CredentialFiles()),
	}
	forges, identities := buildForges(cfg.VCS.Forges, creds)
	repos := buildRepoConfigs(cfg.VCS.Repositories)
	cat, err := corevcs.NewCatalog(bo.registry, forges, repos)
	if err != nil {
		return nil, nil, fmt.Errorf("vcs: catalog: %w", err)
	}

	// The gate added the workspace directory to the path scope, resolved
	// against its own project root; clone exactly there.
	wsDir := gate.VCSWorkspaceDir()
	if wsDir == "" {
		wsDir = cfg.VCS.EffectiveWorkspaceDir(cwd)
	}
	suite := &Suite{
		catalog:       cat,
		gate:          gate,
		workspaceDir:  wsDir,
		protectedDirs: protectedDirs(cwd),
		projectDirs:   projectDirs(cwd),
		foldCase:      runtime.GOOS == "darwin" || runtime.GOOS == "windows",
		policy: corevcs.Policy{
			MaxCloneBytes: cfg.VCS.MaxCloneBytes,
			BranchPrefix:  cfg.VCS.BranchPrefix,
			CacheDir:      filepath.Join(wsDir, ".cache"),
		},
		identities: identities,
		eventSink:  bo.eventSink,
		workspaces: make(map[string]*corevcs.Workspace),
		locks:      make(map[string]*sync.Mutex),
		warn:       slog.Warn,
	}

	built, err := suite.buildTools(cfg.Tools.Disable)
	if err != nil {
		return nil, nil, err
	}
	return suite, built, nil
}

// checkForgeTokenEnv refuses a forge token_env that another (non-vcs)
// field of the same config also names as a credential variable, such as
// a provider API key or the attach token, that the host reserves
// (WithReservedEnv), or that the daemon reads implicitly
// (implicitCredentialEnv). Every *_env name is withheld
// from child processes (Config.EnvRefs), the forge's own included, so the
// withheld set alone cannot tell a forge token from another daemon
// credential; the config can. A forge token is sent to the forge host, so
// it must be a variable that holds that token and nothing else.
func checkForgeTokenEnv(cfg *config.Config, hostReserved []string) error {
	other := *cfg
	other.VCS = config.VCSConfig{}
	reserved := append(append(other.EnvRefs(), hostReserved...), implicitCredentialEnv...)
	for i, f := range cfg.VCS.Forges {
		name := strings.TrimSpace(f.TokenEnv)
		if name != "" && slices.Contains(reserved, name) {
			return fmt.Errorf("vcs: vcs.forges[%d] (%s): token_env %s is also used as a credential by another setting or the model provider; give the forge token a variable of its own", i, strings.TrimSpace(f.Name), name)
		}
	}
	return nil
}

// implicitCredentialEnv are credential variables the daemon reads without
// any config field naming them: the model API keys pkg/models falls back
// to and auto-detects a provider from. Config.EnvRefs cannot list them.
var implicitCredentialEnv = []string{"GOOGLE_API_KEY", "GEMINI_API_KEY", "ANTHROPIC_API_KEY"}

// forgeCredentialSources is what buildForges needs to turn token_env and
// token_file into credentials.
type forgeCredentialSources struct {
	getenv func(string) string
	gate   *permissions.Gate
	// configFiles are the config's caller-credential files
	// (Config.CredentialFiles), refused even when a forge names one
	// literally.
	configFiles *childenv.FileSet
}

func newFileSet(paths []string) *childenv.FileSet {
	fs := &childenv.FileSet{}
	fs.Add(paths...)
	return fs
}

// checkedTokenFile is corevcs.TokenFile behind the gate's secret-source
// check. The check runs on every read, as the read itself does, so a
// path re-pointed after startup is refused too.
type checkedTokenFile struct {
	forge string
	path  string
	src   forgeCredentialSources
}

func (t checkedTokenFile) Token(ctx context.Context) (string, error) {
	if err := t.src.gate.CheckSecretSourceFile(t.path); err != nil {
		return "", corevcs.Errorf(corevcs.CodeForgeUnauthorized, t.forge, "credential file refused: %w", err)
	}
	if t.src.configFiles != nil {
		if _, hit := t.src.configFiles.Match(t.path); hit {
			return "", corevcs.Errorf(corevcs.CodeForgeUnauthorized, t.forge,
				"credential file refused: %s is one of the daemon's caller credential files (%w)", t.path, permissions.ErrProtectedSecretSource)
		}
	}
	return corevcs.TokenFile(t.path).Token(ctx)
}

func (t checkedTokenFile) String() string             { return "TokenFile(" + t.path + ")" }
func (t checkedTokenFile) GoString() string           { return t.String() }
func (t checkedTokenFile) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(t.String())) }

func buildForges(specs []config.VCSForgeConfig, src forgeCredentialSources) ([]corevcs.Forge, map[string]corevcs.Identity) {
	out := make([]corevcs.Forge, 0, len(specs))
	identities := make(map[string]corevcs.Identity, len(specs))
	for _, f := range specs {
		var cred corevcs.Credential
		switch {
		case strings.TrimSpace(f.TokenFile) != "":
			cred = checkedTokenFile{forge: strings.TrimSpace(f.Name), path: f.ExpandedTokenFile(), src: src}
		case strings.TrimSpace(f.TokenEnv) != "":
			envName := strings.TrimSpace(f.TokenEnv)
			getenv := src.getenv
			cred = corevcs.CredentialFunc(func(context.Context) (string, error) {
				return strings.TrimSpace(getenv(envName)), nil
			})
		}
		var id corevcs.Identity
		if f.CommitIdentity != nil {
			id = corevcs.Identity{
				Name:  strings.TrimSpace(f.CommitIdentity.Name),
				Email: strings.TrimSpace(f.CommitIdentity.Email),
			}
			identities[strings.TrimSpace(f.Name)] = id
		}
		out = append(out, corevcs.Forge{
			Name:                strings.TrimSpace(f.Name),
			Provider:            strings.TrimSpace(f.Provider),
			Host:                strings.TrimSpace(f.Host),
			Scheme:              strings.TrimSpace(f.Scheme),
			Port:                f.Port,
			Cred:                cred,
			Username:            strings.TrimSpace(f.Username),
			CAFile:              strings.TrimSpace(f.CAFile),
			CommitIdentity:      id,
			ProposalURLTemplate: proposalURLTemplateAliases.Replace(strings.TrimSpace(f.ProposalURLTemplate)),
		})
	}
	return out, identities
}

// proposalURLTemplateAliases maps the placeholder names the configuration
// reference documented before core-vcs settled on {base} and {branch}, so a
// template written against either spelling renders.
var proposalURLTemplateAliases = strings.NewReplacer("{target}", "{base}", "{source}", "{branch}")

// protectedDirs lists the directories a working copy must never be or
// contain: cwd, the process working directory, the user's home directory
// and the filesystem root, each lexically and symlink-resolved.
func protectedDirs(cwd string) []string {
	var out []string
	add := func(p string) {
		if strings.TrimSpace(p) == "" {
			return
		}
		for _, c := range []string{filepath.Clean(p), resolvedOrSelf(p)} {
			if abs, err := filepath.Abs(c); err == nil && !slices.Contains(out, abs) {
				out = append(out, abs)
			}
		}
	}
	add(cwd)
	if wd, err := os.Getwd(); err == nil {
		add(wd)
	}
	if home, err := os.UserHomeDir(); err == nil {
		add(home)
	}
	add(string(filepath.Separator))
	return out
}

// projectDirs lists cwd and the process working directory as absolute,
// lexically clean paths. The filesystem root and the home directory are
// left out even when one is the working directory (a container started in
// /): they are not a checked-out tree, and treating them as one would
// refuse every workspace_dir whose path crosses a symbolic link.
func projectDirs(cwd string) []string {
	home, _ := os.UserHomeDir()
	wd, _ := os.Getwd()
	var out []string
	for _, p := range []string{cwd, wd} {
		if strings.TrimSpace(p) == "" {
			continue
		}
		abs, err := filepath.Abs(p)
		if err != nil || abs == string(filepath.Separator) || (home != "" && abs == filepath.Clean(home)) || slices.Contains(out, abs) {
			continue
		}
		out = append(out, abs)
	}
	return out
}

func resolvedOrSelf(p string) string {
	if r, err := permissions.ResolvePath(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

func buildRepoConfigs(specs []config.VCSRepositoryConfig) []corevcs.RepoConfig {
	out := make([]corevcs.RepoConfig, 0, len(specs))
	for _, r := range specs {
		out = append(out, corevcs.RepoConfig{
			Forge:      strings.TrimSpace(r.Forge),
			Repository: strings.TrimSpace(r.Repository),
			Role:       corevcs.Role(strings.TrimSpace(r.Role)),
			BaseBranch: strings.TrimSpace(r.BaseBranch),
		})
	}
	return out
}

func (s *Suite) resolveRepo(value string) (corevcs.Repo, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		if repo, ok := s.catalog.GitOps(); ok {
			return repo, nil
		}
		if repos := s.catalog.Repos(); len(repos) == 1 {
			return repos[0], nil
		}
	}
	return s.catalog.Resolve(trimmed)
}

// sessionTree returns the session tree of ctx's session (SessionTree), or
// "" when ctx carries no session.
func sessionTree(ctx adkagent.Context) string {
	if ctx == nil {
		return ""
	}
	return SessionTree(ctx.SessionID())
}

// repoDestDir is where vcs_clone puts repo for a session tree:
// <workspace_dir>/sessions/<tree segment>/<host>/<repo path>, or
// <workspace_dir>/<host>/<repo path> when there is no session. It is also
// the working copy's key in workspaces and locks.
func (s *Suite) repoDestDir(tree string, repo corevcs.Repo) string {
	host := repo.Ref.Host
	if host == "" {
		host = repo.Forge.Name
	}
	segments := []string{s.workspaceDir}
	if tree != "" {
		segments = append(segments, sessionsDirName, sessionSegment(tree))
	}
	segments = append(segments, sanitizeSegment(host))
	for _, part := range strings.Split(repo.Ref.Path, "/") {
		if part != "" {
			segments = append(segments, sanitizeSegment(part))
		}
	}
	return filepath.Join(segments...)
}

// lockWorkspace takes the lock for the working copy at key (its
// destination directory) and returns its unlock. One small mutex per
// working copy the process has touched.
func (s *Suite) lockWorkspace(key string) func() {
	s.mu.Lock()
	l := s.locks[key]
	if l == nil {
		l = &sync.Mutex{}
		s.locks[key] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func sanitizeSegment(seg string) string {
	var b strings.Builder
	for _, r := range seg {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	res := strings.Trim(b.String(), ".")
	if res == "" {
		return "_"
	}
	return res
}

// setWorkspace records (ws != nil) or forgets (ws == nil) a working copy.
// The caller holds the copy's lock.
func (s *Suite) setWorkspace(key string, ws *corevcs.Workspace) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ws == nil {
		delete(s.workspaces, key)
		return
	}
	s.workspaces[key] = ws
}

// lookupWorkspace resolves repoValue to this session tree's working copy and
// returns it locked; the caller must call unlock when done with it, error or
// not.
func (s *Suite) lookupWorkspace(ctx adkagent.Context, repoValue string) (repo corevcs.Repo, ws *corevcs.Workspace, unlock func(), err error) {
	repo, err = s.resolveRepo(repoValue)
	if err != nil {
		return corevcs.Repo{}, nil, func() {}, err
	}
	tree := sessionTree(ctx)
	key := s.repoDestDir(tree, repo)
	unlock = s.lockWorkspace(key)
	s.mu.Lock()
	ws = s.workspaces[key]
	s.mu.Unlock()
	if ws == nil {
		unlock()
		return corevcs.Repo{}, nil, func() {}, fmt.Errorf("vcs: repository %q has not been cloned in this session; call vcs_clone first", repo.Ref.Path)
	}
	return repo, ws, unlock, nil
}

func (s *Suite) commitIdentity(forgeName string) corevcs.Identity {
	if id, ok := s.identities[forgeName]; ok && (id.Name != "" || id.Email != "") {
		if id.Name == "" {
			id.Name = "core-agent[bot]"
		}
		if id.Email == "" {
			id.Email = "core-agent@localhost"
		}
		return id
	}
	return corevcs.Identity{
		Name:  "core-agent[bot]",
		Email: "core-agent@localhost",
	}
}

func (s *Suite) effectiveBranchPrefix() string {
	if p := strings.TrimSpace(s.policy.BranchPrefix); p != "" {
		return p
	}
	return corevcs.DefaultBranchPrefix
}

func (s *Suite) emitEvent(ctx adkagent.Context, ev Event) {
	if s.eventSink == nil {
		return
	}
	if ctx != nil {
		if ev.AppName == "" {
			ev.AppName = ctx.AppName()
		}
		if ev.UserID == "" {
			ev.UserID = ctx.UserID()
		}
		if ev.SessionID == "" {
			ev.SessionID = ctx.SessionID()
		}
	}
	s.eventSink(ctx, ev)
}

func (s *Suite) buildTools(disabled []string) ([]tool.Tool, error) {
	disableSet := make(map[string]bool, len(disabled))
	for _, name := range disabled {
		disableSet[strings.TrimSpace(name)] = true
	}

	type spec struct {
		name string
		ctor func() (tool.Tool, error)
	}
	specs := []spec{
		{"vcs_capabilities", s.newCapabilitiesTool},
		{"vcs_clone", s.newCloneTool},
		{"vcs_status", s.newStatusTool},
		{"vcs_diff", s.newDiffTool},
		{"vcs_log", s.newLogTool},
		{"vcs_commit", s.newCommitTool},
		{"vcs_publish", s.newPublishTool},
		{"vcs_propose", s.newProposeTool},
		{"vcs_proposal_view", s.newProposalViewTool},
		{"vcs_proposal_list", s.newProposalListTool},
		{"vcs_proposal_comment", s.newProposalCommentTool},
	}

	out := make([]tool.Tool, 0, len(specs))
	registered := make([]string, 0, len(specs))
	for _, sp := range specs {
		if disableSet[sp.name] {
			continue
		}
		tl, err := sp.ctor()
		if err != nil {
			return nil, fmt.Errorf("vcs: build %s: %w", sp.name, err)
		}
		out = append(out, tl)
		registered = append(registered, sp.name)
	}
	if len(registered) > 0 {
		s.gate.RegisterPlanGatedTools(registered...)
	}
	return out, nil
}

// newTool is a tiny helper around functiontool.New.
func newTool[In, Out any](name, desc string, fn functiontool.Func[In, Out]) (tool.Tool, error) {
	return functiontool.New(functiontool.Config{
		Name:        name,
		Description: desc,
	}, fn)
}

const maxGateDiffBytes = 4096

func truncateDiffForGate(diff string) string {
	if len(diff) <= maxGateDiffBytes {
		return diff
	}
	return diff[:maxGateDiffBytes] + "\n... [diff truncated]"
}
